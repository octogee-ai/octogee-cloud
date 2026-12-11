import { describe, expect, it } from "vitest";
import { parse } from "yaml";

import { findDoc, useUmbrellaChart } from "./helpers/umbrella-chart";

const chart = useUmbrellaChart("octogee-api-pdb-");

describe("octogee-api PodDisruptionBudget", () => {
  it("omits the PodDisruptionBudget at single-replica default and renders minAvailable: 1 when replicas > 1", () => {
    const singleOut = chart.helmTemplate();
    expect((parse(findDoc(singleOut, "Deployment", "octogee-api")!) as { spec: { replicas: number } }).spec.replicas).toBe(1);
    expect(findDoc(singleOut, "PodDisruptionBudget", "octogee-api")).toBeNull();

    const multiOut = chart.helmTemplate({ sets: { "octogee-api.replicas": "2" } });
    expect((parse(findDoc(multiOut, "Deployment", "octogee-api")!) as { spec: { replicas: number } }).spec.replicas).toBe(2);
    const pdb = findDoc(multiOut, "PodDisruptionBudget", "octogee-api");
    expect(pdb).not.toBeNull();
    expect((parse(pdb!) as { spec: { minAvailable: number } }).spec.minAvailable).toBe(1);
  });
});
