import { mkdtempSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { describe, expect, it } from "vitest";

import { deploymentTargetSettings, requireHostedDeploymentSettings } from "./deployment-environment.js";
import { renderDeploymentTargetHelmValues } from "./render-deployment-target-helm-values.js";

describe("deployment target Helm values", () => {
  it("renders every active Central value from one exact target", () => {
    const rendered = renderDeploymentTargetHelmValues(
      requireHostedDeploymentSettings(deploymentTargetSettings("test-central")),
    );

    expect(rendered).toContain('deploymentTargetId: "test-central"');
    expect(rendered).toContain('deploymentProjectId: "octogee-test"');
    expect(rendered).toContain('customerHostingProjectId: "example-test-hosting"');
    expect(rendered.match(/customerHostingProjectId:/g)).toHaveLength(1);
    expect(rendered).not.toContain("OCTOGEE_CUSTOMER_HOSTING_PROJECT_ID:");
    expect(rendered).not.toContain("projectPublisher:");
    expect(rendered).not.toContain("platformComputeClass");
    expect(rendered).toContain(`projectRunner:
  apiServerEgressCidrs: ["10.128.0.87/32","34.118.224.1/32"]`);
    expect(rendered).not.toContain("networkPolicy:");
    expect(rendered).not.toContain("enforceDefaultDeny");
    expect(rendered).not.toContain("projectRunnerImage:");
    expect(rendered).toContain('connectionName: "octogee-test:us-central1:octogee-pg"');
    expect(rendered).toContain(
      'repository: "us-central1-docker.pkg.dev/octogee/octogee/octogee-api"',
    );
    expect(rendered).toContain(`llmBroker:
  image:
    repository: "us-central1-docker.pkg.dev/octogee/octogee/llm-broker"`);
    expect(rendered).toContain(
      'OCTOGEE_KMS_KEY_NAME: "projects/octogee-test/locations/us-central1/keyRings/octogee-creds/cryptoKeys/integrations-at-rest"',
    );
    expect(rendered).toContain(
      'gcpServiceAccount: "octogee-glm-controller@octogee-test.iam.gserviceaccount.com"',
    );
    expect(rendered).toContain(
      'MM_URL: "http://mattermost.octogee-test.svc.cluster.local:8065"',
    );
    expect(rendered).toContain(
      'MM_INTERNAL_URL: "http://mattermost.octogee-test.svc.cluster.local:8065"',
    );
    expect(rendered).not.toMatch(/^(artifactWorker|opsAgent):/m);
    expect(rendered).toContain(`edgeIngress:
  staticIpName: "workspace-api-ip"`);
    expect(rendered).toContain(`gateway-edge:
  ingress:
    staticIpName: "workspace-api-ip"`);
    expect(rendered).toContain(`mattermost:
  ingress:
    staticIpName: "mattermost-ip-test"`);
    expect(rendered).toContain(`gitea:
  webIngress:
    staticIpName: "gitea-ip-test"`);
    expect(rendered).toContain(`gatewayFleet:
  previewIngress:
    staticIpName: "preview-ip-test"`);
    expect(rendered).not.toContain("us-west1");
    expect(rendered).not.toContain("octogee-data-test");
  });

  it.each([
    ["prod-central", "workspace-api-ip", "mattermost-ip", "gitea-ip", "preview-ip"],
    ["test-central", "workspace-api-ip", "mattermost-ip-test", "gitea-ip-test", "preview-ip-test"],
  ])(
    "renders the canonical ingress identities for %s",
    (targetId, edge, mattermost, gitea, preview) => {
      const rendered = renderDeploymentTargetHelmValues(
        requireHostedDeploymentSettings(deploymentTargetSettings(targetId)),
      );

      expect(rendered).toContain(`edgeIngress:\n  staticIpName: "${edge}"`);
      expect(rendered).toContain(`gateway-edge:\n  ingress:\n    staticIpName: "${edge}"`);
      expect(rendered).toContain(`mattermost:\n  ingress:\n    staticIpName: "${mattermost}"`);
      expect(rendered).toContain(`gitea:\n  webIngress:\n    staticIpName: "${gitea}"`);
      expect(rendered).toContain(`gatewayFleet:\n  previewIngress:\n    staticIpName: "${preview}"`);
    },
  );

  it.each([
    ["prod-central", "10.128.0.2/32"],
    ["test-central", "10.128.0.87/32"],
  ])(
    "renders the exact central project runner API-server destinations without overriding networkPolicy for %s",
    (targetId, apiServer) => {
      const rendered = renderDeploymentTargetHelmValues(requireHostedDeploymentSettings(deploymentTargetSettings(targetId)));
      expect(rendered).toContain(`projectRunner:
  apiServerEgressCidrs: ["${apiServer}","34.118.224.1/32"]`);
      expect(rendered).not.toContain("networkPolicy:");
      expect(rendered).not.toContain("enforceDefaultDeny");
    },
  );

  it("renders networkPolicy when networkBoundary is configured on the deployment target", () => {
    const base = requireHostedDeploymentSettings(deploymentTargetSettings("test-central"));
    const rendered = renderDeploymentTargetHelmValues({
      ...base,
      networkBoundary: {
        controlPlaneCidr: "172.20.16.16/28",
        privateServicesCidr: "172.24.0.0/16",
      },
    });
    expect(rendered).toContain(`networkPolicy:
  enforceDefaultDeny: true
  controlPlaneCidr: "172.20.16.16/28"
  privateServicesCidr: "172.24.0.0/16"`);
  });

  it.each(["prod-central", "test-central"])(
    "emits no platform compute class for %s",
    (targetId) => {
      expect(renderDeploymentTargetHelmValues(requireHostedDeploymentSettings(deploymentTargetSettings(targetId))))
        .not.toContain("ComputeClass");
    },
  );

  it("runs through a symlinked temporary-worktree entrypoint", () => {
    const temp = mkdtempSync(path.join(tmpdir(), "octogee-helm-renderer-entrypoint-"));
    const linkedEntrypoint = path.join(temp, "render-deployment-target-helm-values.js");
    symlinkSync(
      path.resolve(import.meta.dirname, "../dist/render-deployment-target-helm-values.js"),
      linkedEntrypoint,
    );

    const result = spawnSync(process.execPath, [linkedEntrypoint, "--target=test-central"], {
      encoding: "utf8",
    });

    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain('deploymentTargetId: "test-central"');
  });
});
