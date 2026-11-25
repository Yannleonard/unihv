import { describe, expect, it } from "vitest";
import {
  counterRate,
  engineSentence,
  isContainerRunningConflict,
  isProtectedVolumeName,
  isRemoteTemplate,
  pushSample,
  remoteCatalogName,
  remoteToTemplate,
} from "./containers";

describe("isProtectedVolumeName (mirrors server nameLooksLikeData)", () => {
  it("matches names containing castor-data, case-insensitively", () => {
    expect(isProtectedVolumeName("castor-data")).toBe(true);
    expect(isProtectedVolumeName("unihv_castor-data")).toBe(true);
    expect(isProtectedVolumeName("Castor-Data-2")).toBe(true);
  });
  it("matches castor_data only as the whole name", () => {
    expect(isProtectedVolumeName("castor_data")).toBe(true);
    expect(isProtectedVolumeName("CASTOR_DATA")).toBe(true);
    expect(isProtectedVolumeName("stack_castor_data")).toBe(false);
  });
  it("does not flag ordinary volumes, whatever their mountpoint", () => {
    expect(isProtectedVolumeName("pgdata")).toBe(false);
    expect(isProtectedVolumeName("data")).toBe(false);
    expect(isProtectedVolumeName("")).toBe(false);
  });
});

describe("isContainerRunningConflict", () => {
  it("accepts the server's container-running 409", () => {
    expect(
      isContainerRunningConflict({
        status: 409,
        code: "conflict",
        message: "Container is running — stop it first, or remove with force.",
      }),
    ).toBe(true);
  });
  it("rejects a generic 409 conflict", () => {
    expect(
      isContainerRunningConflict({
        status: 409,
        code: "conflict",
        message: "The request conflicts with the current state.",
      }),
    ).toBe(false);
  });
  it("rejects protected_resource and other statuses", () => {
    expect(
      isContainerRunningConflict({ status: 409, code: "protected_resource", message: "Container is running" }),
    ).toBe(false);
    expect(isContainerRunningConflict({ status: 500, code: "conflict", message: "Container is running" })).toBe(
      false,
    );
    expect(isContainerRunningConflict({})).toBe(false);
  });
});

describe("counterRate", () => {
  it("is null with fewer than two samples", () => {
    expect(counterRate([])).toBeNull();
    expect(counterRate([{ t: 0, value: 10 }])).toBeNull();
  });
  it("divides the byte delta by the elapsed seconds", () => {
    expect(
      counterRate([
        { t: 1000, value: 1000 },
        { t: 3000, value: 5000 },
      ]),
    ).toBe(2000);
  });
  it("averages over the whole window (first to last)", () => {
    expect(
      counterRate([
        { t: 0, value: 0 },
        { t: 1000, value: 0 },
        { t: 2000, value: 300 },
        { t: 4000, value: 400 },
      ]),
    ).toBe(100);
  });
  it("is 0 for an idle counter", () => {
    expect(
      counterRate([
        { t: 0, value: 42 },
        { t: 5000, value: 42 },
      ]),
    ).toBe(0);
  });
  it("is null when no time elapsed", () => {
    expect(
      counterRate([
        { t: 5, value: 1 },
        { t: 5, value: 2 },
      ]),
    ).toBeNull();
  });
  it("is null when the counter reset inside the window", () => {
    expect(
      counterRate([
        { t: 0, value: 900 },
        { t: 1000, value: 10 },
      ]),
    ).toBeNull();
    expect(
      counterRate([
        { t: 0, value: 100 },
        { t: 1000, value: 5 },
        { t: 2000, value: 200 },
      ]),
    ).toBeNull();
  });
  it("is null for non-finite input", () => {
    expect(
      counterRate([
        { t: 0, value: Number.NaN },
        { t: 1000, value: 5 },
      ]),
    ).toBeNull();
  });
});

describe("pushSample", () => {
  it("keeps only the newest max samples and does not mutate", () => {
    const a = [
      { t: 1, value: 1 },
      { t: 2, value: 2 },
    ];
    const b = pushSample(a, { t: 3, value: 3 }, 2);
    expect(b).toEqual([
      { t: 2, value: 2 },
      { t: 3, value: 3 },
    ]);
    expect(a).toHaveLength(2);
  });
});

describe("remote templates", () => {
  const rt = {
    name: "Whoami",
    slug: "whoami",
    category: "Remote",
    image: "traefik/whoami:latest",
    description: "",
    ports: [80],
    env: [{ key: "A", value: "1", required: false }],
    volumes: null,
    logoUrl: "https://example.com/logo.png",
    source: "remote:community",
  };
  it("maps the catalog shape onto the card shape", () => {
    const t = remoteToTemplate(rt);
    expect(t.id).toBe("");
    expect(t.logo).toBe("https://example.com/logo.png");
    expect(t.source).toBe("remote:community");
    expect(t.volumes).toEqual([]);
    expect(t.ports).toEqual([80]);
    expect(t.env).toEqual([{ key: "A", value: "1", required: false }]);
  });
  it("tolerates null arrays", () => {
    const t = remoteToTemplate({ ...rt, ports: null, env: null });
    expect(t.ports).toEqual([]);
    expect(t.env).toEqual([]);
  });
  it("identifies remote sources", () => {
    expect(isRemoteTemplate({ source: "remote:community" })).toBe(true);
    expect(isRemoteTemplate({ source: "custom" })).toBe(false);
    expect(isRemoteTemplate({ source: "builtin" })).toBe(false);
    expect(remoteCatalogName("remote:community")).toBe("community");
    expect(remoteCatalogName("custom")).toBe("");
  });
});

describe("engineSentence", () => {
  it("adds a final period only when missing", () => {
    expect(engineSentence("No container engine is connected")).toBe("No container engine is connected.");
    expect(engineSentence("Docker is unreachable.")).toBe("Docker is unreachable.");
  });
  it("states that the state is unknown when there is no message", () => {
    expect(engineSentence("")).toBe("The container engine state of this host is unknown.");
    expect(engineSentence(undefined)).toBe("The container engine state of this host is unknown.");
  });
});
