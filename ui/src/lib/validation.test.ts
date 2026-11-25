// ui/src/lib/validation.test.ts
import { describe, it, expect } from "vitest";
import { groupPermissions, passwordError, permissionGroupOf, usernameError } from "./validation";

describe("usernameError (mirrors validate.go usernamePattern)", () => {
  it("accepts 3-32 chars of letters, digits, '.', '-', '_'", () => {
    expect(usernameError("abc")).toBe("");
    expect(usernameError("a.b-c_D9")).toBe("");
    expect(usernameError("a".repeat(32))).toBe("");
  });
  it("rejects too short, too long and other characters", () => {
    expect(usernameError("ab")).not.toBe("");
    expect(usernameError("a".repeat(33))).not.toBe("");
    expect(usernameError("john doe")).not.toBe("");
    expect(usernameError("john@corp")).not.toBe("");
    expect(usernameError("")).not.toBe("");
  });
});

describe("passwordError (mirrors validate.go validatePassword)", () => {
  it("requires at least 12 bytes", () => {
    expect(passwordError("a".repeat(11))).not.toBe("");
    expect(passwordError("a".repeat(12))).toBe("");
  });
  it("counts bytes like the server (Go len)", () => {
    // 6 two-byte characters = 12 bytes: accepted by the server.
    expect(passwordError("é".repeat(6))).toBe("");
  });
  it("caps at 1024 bytes", () => {
    expect(passwordError("a".repeat(1024))).toBe("");
    expect(passwordError("a".repeat(1025))).toBe("Password is too long.");
  });
});

describe("groupPermissions", () => {
  it("drops duplicates such as the catalog's double vm.storage.read", () => {
    const groups = groupPermissions(["vm.storage.read", "vm.read", "vm.storage.read"]);
    expect(groups).toEqual([{ group: "Virtual machines", perms: ["vm.read", "vm.storage.read"] }]);
  });

  it("groups by the real catalog domains instead of 'Other'", () => {
    expect(permissionGroupOf("*")).toBe("Superuser");
    expect(permissionGroupOf("vm.power")).toBe("Virtual machines");
    expect(permissionGroupOf("v2v.migrate")).toBe("V2V migration");
    expect(permissionGroupOf("replication.write")).toBe("Replication");
    expect(permissionGroupOf("storage.backend.read")).toBe("Storage backends");
    expect(permissionGroupOf("finops.read")).toBe("FinOps");
    expect(permissionGroupOf("insights.read")).toBe("Insights");
    expect(permissionGroupOf("alarms.write")).toBe("Alarms");
    expect(permissionGroupOf("helm.repo.read")).toBe("Helm");
    expect(permissionGroupOf("marketplace.catalog.read")).toBe("Marketplace");
    expect(permissionGroupOf("auth.provider.write")).toBe("Authentication providers");
    expect(permissionGroupOf("inventory.read")).toBe("Inventory");
    expect(permissionGroupOf("docker.image.pull")).toBe("Docker");
    expect(permissionGroupOf("k8s.pod.read")).toBe("Kubernetes");
    expect(permissionGroupOf("rbac.user.read")).toBe("Users & roles");
    expect(permissionGroupOf("something.new")).toBe("Other");
  });

  it("orders sections with Superuser first and Other last, perms sorted", () => {
    const groups = groupPermissions(["zzz.unknown", "settings.read", "docker.image.read", "*", "docker.container.read"]);
    expect(groups.map((g) => g.group)).toEqual(["Superuser", "Docker", "Settings", "Other"]);
    expect(groups[1].perms).toEqual(["docker.container.read", "docker.image.read"]);
  });

  it("tolerates a null catalog and blank entries", () => {
    expect(groupPermissions(null)).toEqual([]);
    expect(groupPermissions(["", "  "])).toEqual([]);
  });
});
