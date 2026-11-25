// live_metrics.go reads REAL performance data from the XAPI round-robin databases
// through the documented HTTP handler
//
//	GET /rrd_updates?start=<unix seconds>&cf=AVERAGE[&interval=<s>][&host=true][&vm_uuid=<uuid>]
//
// whose XML answer is
//
//	<xport><meta><start/><step/><end/><rows/><columns/>
//	  <legend><entry>AVERAGE:vm:<uuid>:cpu0</entry>...</legend></meta>
//	  <data><row><t>1213617600</t><v>0.0282</v>...</row>...</data></xport>
//
// Rows are newest-first and a missing value is "NaN". Each XAPI host serves the
// RRDs of the VMs RESIDENT on it, so the request is sent to the host the entity
// lives on. Nothing is synthesized: a VM that has no RRD columns (halted, or not
// yet sampled) yields an empty series.
package xen

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	vp "github.com/gtek-it/castor/server/internal/vprovider"
)

// rrdMaxBytes caps the size of an /rrd_updates answer we are willing to parse.
const rrdMaxBytes = 64 << 20

type rrdXport struct {
	Meta struct {
		Start  int64    `xml:"start"`
		Step   int64    `xml:"step"`
		End    int64    `xml:"end"`
		Legend []string `xml:"legend>entry"`
	} `xml:"meta"`
	Rows []struct {
		T int64    `xml:"t"`
		V []string `xml:"v"`
	} `xml:"data>row"`
}

var (
	reCPU     = regexp.MustCompile(`^cpu\d+$`)
	reVIF     = regexp.MustCompile(`^vif_[^_]+_(rx|tx)$`)
	reVBD     = regexp.MustCompile(`^vbd_[^_]+_(read|write)$`)
	rePIF     = regexp.MustCompile(`^pif_[^_]+_(rx|tx)$`)
	rePIFAggr = regexp.MustCompile(`^pif_aggr_(rx|tx)$`)
)

// hostBase returns the HTTP base URL of a pool member: the configured endpoint for
// the pool master (or when the host has no address), otherwise the member's own
// management address with the endpoint's scheme and port.
func (b *liveBackend) hostBase(ctx context.Context, host string) (string, error) {
	if host == "" {
		return b.base, nil
	}
	pool, err := b.fetchPool(ctx)
	if err != nil {
		return "", err
	}
	if pool == nil || pool.MasterRef == host {
		return b.base, nil
	}
	rec, err := b.record(ctx, "host", host)
	if err != nil {
		return "", err
	}
	addr := strings.TrimSpace(rec.field("address").text())
	if addr == "" {
		return b.base, nil
	}
	u, err := url.Parse(b.base)
	if err != nil {
		return "", err
	}
	if strings.Contains(addr, ":") { // IPv6 literal
		addr = "[" + addr + "]"
	}
	if port := u.Port(); port != "" {
		addr += ":" + port
	}
	return u.Scheme + "://" + addr, nil
}

// metrics returns the RRD samples of one VM ("vm") or host ("host") identified by
// its uuid, read from the XAPI host at base.
func (b *liveBackend) metrics(ctx context.Context, base, kind, uuid string, window vp.MetricWindow) ([]vp.MetricSample, error) {
	since := window.Since
	if since.IsZero() {
		since = time.Now().Add(-5 * time.Minute)
	}
	q := url.Values{}
	q.Set("start", strconv.FormatInt(since.Unix(), 10))
	q.Set("cf", "AVERAGE")
	if window.StepSecond > 0 {
		q.Set("interval", strconv.Itoa(window.StepSecond))
	}
	if kind == "host" {
		q.Set("host", "true")
	} else {
		q.Set("vm_uuid", uuid)
	}
	resp, err := b.httpGetAt(ctx, base, "/rrd_updates", q)
	if err != nil {
		// A VM that has only just started has no round-robin archive yet: XAPI
		// answers HTTP 500 "Rrd.No_RRA_Available" (seen on XCP-ng 8.3). That is
		// "no sample yet", not a failure — and no sample is invented.
		var he *httpError
		if errors.As(err, &he) && strings.Contains(he.body, "No_RRA_Available") {
			return nil, nil
		}
		return nil, err
	}
	defer resp.Body.Close()
	var x rrdXport
	if err := xml.NewDecoder(io.LimitReader(resp.Body, rrdMaxBytes)).Decode(&x); err != nil {
		return nil, fmt.Errorf("xen: decode /rrd_updates: %w", err)
	}
	return rrdSamples(&x, kind, uuid, window), nil
}

// rrdSamples turns the columns belonging to (kind, uuid) into contract samples,
// oldest first. A row is kept only when at least one column THE CONTRACT USES holds a
// number: a row that is all NaN, or whose only numbers sit in columns we do not
// report (runstate_*, memory_target, latencies...), is dropped instead of becoming
// an all-zero sample.
//
// VM CPU: the average of the cpuN columns; XAPI versions that only publish
// "cpu_usage" (the same 0..1 fraction, already averaged over the vCPUs) are read
// from it. VM memory: "memory" is what the domain currently holds; the guest-used
// figure needs "memory_internal_free", which only a guest with the Xen tools
// publishes - without it MemUsageBytes is the memory the domain holds on the host
// (the same fallback as the KVM provider's balloon figure).
//
// Units: XAPI reports cpuN / cpu_avg as a 0..1 fraction, VM "memory" in bytes,
// "memory_internal_free" and host memory_*_kib in KiB, and network / disk
// throughput as bytes PER SECOND. The contract fields are byte counts, so a rate is
// multiplied by the RRD step: Net*/Disk* are the bytes moved during that sample
// interval.
func rrdSamples(x *rrdXport, kind, uuid string, window vp.MetricWindow) []vp.MetricSample {
	cols := map[int]string{}
	hasAggr, hasCPUAvg := false, false
	for i, entry := range x.Meta.Legend {
		parts := strings.SplitN(entry, ":", 4)
		if len(parts) != 4 || parts[1] != kind || !strings.EqualFold(parts[2], uuid) {
			continue
		}
		cols[i] = parts[3]
		if rePIFAggr.MatchString(parts[3]) {
			hasAggr = true
		}
		if parts[3] == "cpu_avg" {
			hasCPUAvg = true
		}
	}
	if len(cols) == 0 {
		return []vp.MetricSample{}
	}
	step := float64(x.Meta.Step)
	if step <= 0 {
		step = 1
	}
	out := make([]vp.MetricSample, 0, len(x.Rows))
	for _, row := range x.Rows {
		ts := time.Unix(row.T, 0).UTC()
		if !window.Until.IsZero() && ts.After(window.Until) {
			continue
		}
		if !window.Since.IsZero() && ts.Before(window.Since) {
			continue
		}
		var (
			cpuSum                float64
			cpuN, seen            int
			mem, memFreeKiB       float64
			haveMem, haveFree     bool
			totKiB, freeKiB       float64
			haveTot, haveHostFree bool
			rx, tx, dRead, dWrite float64
			cpuAvg, cpuUsage      float64
			haveCPUAvg, haveUsage bool
		)
		for i, name := range cols {
			if i >= len(row.V) {
				continue
			}
			v, err := strconv.ParseFloat(strings.TrimSpace(row.V[i]), 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			seen++
			switch {
			case name == "cpu_usage":
				cpuUsage, haveUsage = v, true
			case name == "cpu_avg":
				cpuAvg, haveCPUAvg = v, true
			case reCPU.MatchString(name):
				cpuSum += v
				cpuN++
			case name == "memory":
				mem, haveMem = v, true
			case name == "memory_internal_free":
				memFreeKiB, haveFree = v, true
			case name == "memory_total_kib":
				totKiB, haveTot = v, true
			case name == "memory_free_kib":
				freeKiB, haveHostFree = v, true
			case reVIF.MatchString(name), rePIFAggr.MatchString(name),
				!hasAggr && rePIF.MatchString(name):
				if strings.HasSuffix(name, "_rx") {
					rx += v
				} else {
					tx += v
				}
			case reVBD.MatchString(name):
				if strings.HasSuffix(name, "_read") {
					dRead += v
				} else {
					dWrite += v
				}
			default:
				seen-- // a column the contract does not report
			}
		}
		if seen == 0 {
			continue
		}
		s := vp.MetricSample{Timestamp: ts}
		switch {
		case hasCPUAvg && haveCPUAvg:
			s.CPUPercent = cpuAvg * 100
		case cpuN > 0:
			s.CPUPercent = cpuSum / float64(cpuN) * 100
		case haveUsage:
			s.CPUPercent = cpuUsage * 100
		}
		if haveMem {
			s.MemLimitBytes = toU64(mem)
			s.MemUsageBytes = toU64(mem)
			if haveFree {
				s.MemUsageBytes = toU64(mem - memFreeKiB*1024)
			}
		}
		if haveTot {
			s.MemLimitBytes = toU64(totKiB * 1024)
			if haveHostFree {
				s.MemUsageBytes = toU64((totKiB - freeKiB) * 1024)
			}
		}
		s.NetRxBytes = toU64(rx * step)
		s.NetTxBytes = toU64(tx * step)
		s.DiskReadBytes = toU64(dRead * step)
		s.DiskWriteBytes = toU64(dWrite * step)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out
}

func toU64(f float64) uint64 {
	if f <= 0 || math.IsNaN(f) {
		return 0
	}
	return uint64(f + 0.5)
}
