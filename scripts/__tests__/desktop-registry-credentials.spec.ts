import { spawnSync } from 'node:child_process';
import path from 'node:path';
import { expect, it } from 'vitest';

const imageDir = path.resolve(__dirname, '../../desktop/image');

it('passes the desktop registry credential helper and preload tests', () => {
  const result = spawnSync('python3', ['-m', 'unittest', 'test_registry_credentials', 'test_pipeline.GatewayPreloadTests'], { cwd: imageDir, encoding: 'utf8', timeout: 60_000 });
  expect(result.status, result.stdout + result.stderr).toBe(0);
}, 70_000);
