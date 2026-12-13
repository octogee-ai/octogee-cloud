import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import path from "node:path";

const repoRoot = path.resolve(__dirname, "../..");
const read = (relativePath: string) => readFileSync(path.join(repoRoot, relativePath), "utf8");

const dockerfileOrderingTargets = [
  {
    file: "platform-api/Dockerfile",
    depsMarker: "RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/platform-api...",
    sourceMarker: "COPY core/src/ ./core/src/",
  },
  {
    file: "platform-api/Dockerfile",
    depsMarker: "RUN cd platform-api/go && go mod download",
    sourceMarker: "COPY platform-api/go/ ./platform-api/go/",
  },
  {
    file: "fleet-controller/Dockerfile",
    depsMarker: "RUN pnpm install --frozen-lockfile --ignore-scripts --filter @octogee/fleet-controller...",
    sourceMarker: "COPY fleet-controller/src ./fleet-controller/src",
  },
  {
    file: "gateway-edge/Dockerfile",
    depsMarker: "COPY gateway-edge/go/go.mod ./gateway-edge/go/",
    sourceMarker: "COPY gateway-edge/go/ ./gateway-edge/go/",
  },
];

describe.each(dockerfileOrderingTargets)("$file keeps deps-before-source layer ordering", ({ file, depsMarker, sourceMarker }) => {
  it("installs dependencies before the source tree is copied in", () => {
    const source = read(file);
    const depsIndex = source.indexOf(depsMarker);
    const sourceIndex = source.indexOf(sourceMarker);
    expect(depsIndex, `expected to find "${depsMarker}" in ${file}`).toBeGreaterThan(-1);
    expect(sourceIndex, `expected to find "${sourceMarker}" in ${file}`).toBeGreaterThan(-1);
    expect(depsIndex).toBeLessThan(sourceIndex);
  });
});
