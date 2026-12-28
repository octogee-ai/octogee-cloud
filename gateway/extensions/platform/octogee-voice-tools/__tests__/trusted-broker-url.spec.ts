import { describe, expect, it } from "vitest";

import { trustedBrokerBaseUrl } from "../trusted-broker-url.js";

describe("trustedBrokerBaseUrl", () => {
  it("accepts only CONTROL_PLANE_NAMESPACE when set and rejects K8S_NAMESPACE", () => {
    const env = {
      CONTROL_PLANE_NAMESPACE: "control-plane",
      K8S_NAMESPACE: "control-plane-gateways",
    };

    expect(trustedBrokerBaseUrl("http://octogee-api.control-plane.svc.cluster.local:3001/", env)).toBe(
      "http://octogee-api.control-plane.svc.cluster.local:3001",
    );
    expect(() =>
      trustedBrokerBaseUrl("http://octogee-api.control-plane-gateways.svc.cluster.local:3001", env),
    ).toThrow(/must target octogee-api or localhost/);
    expect(() =>
      trustedBrokerBaseUrl("http://octogee-api.other-ns.svc.cluster.local:3001", env),
    ).toThrow(/must target octogee-api or localhost/);
  });

  it("falls back to K8S_NAMESPACE when CONTROL_PLANE_NAMESPACE is unset or blank", () => {
    expect(
      trustedBrokerBaseUrl("http://octogee-api.control-plane.svc.cluster.local:3001", {
        CONTROL_PLANE_NAMESPACE: "   ",
        K8S_NAMESPACE: "control-plane",
      }),
    ).toBe("http://octogee-api.control-plane.svc.cluster.local:3001");

    expect(
      trustedBrokerBaseUrl("http://octogee-api.control-plane.svc.cluster.local:3001", {
        K8S_NAMESPACE: "control-plane",
      }),
    ).toBe("http://octogee-api.control-plane.svc.cluster.local:3001");
  });

  it("accepts bare octogee-api and loopback hosts and rejects untrusted URLs", () => {
    expect(trustedBrokerBaseUrl("http://octogee-api:3001/", {})).toBe("http://octogee-api:3001");
    expect(trustedBrokerBaseUrl("http://127.0.0.1:3001", {})).toBe("http://127.0.0.1:3001");
    expect(trustedBrokerBaseUrl("https://localhost:3001", {})).toBe("https://localhost:3001");
    expect(() => trustedBrokerBaseUrl("ftp://octogee-api:3001", {})).toThrow(/absolute http\(s\) URL/);
    expect(() => trustedBrokerBaseUrl("https://evil.example.com", {})).toThrow(
      /must target octogee-api or localhost/,
    );
  });
});
