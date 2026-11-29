import { defineConfig } from 'vitest/config';

export default defineConfig({
  test: {
    server: {
      deps: {
        inline: [/@octogee\/core/],
      },
    },
    setupFiles: ["./src/test-setup/deployment-targets.ts", "./src/test-setup/octogee-entitlements.ts", './src/test-setup/loopback-listen.ts', './src/test-setup/runtime-env.ts'],
    fileParallelism: true,
    testTimeout: 15000,
    exclude: [
      'dist/**',
      'node_modules/**',
    ],
  },
});
