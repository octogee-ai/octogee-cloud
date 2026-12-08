import { configDefaults, defineConfig } from "vitest/config";

const LINUX_HOST_SPECS = [
  "__tests__/desktop-control.spec.ts",
  "__tests__/home-tool-storage-archive.spec.ts",
];

export default defineConfig({
  test: {
    include: ["__tests__/**/*.spec.ts"],
    exclude: [
      ...configDefaults.exclude,
      "dist/**",
      ...(process.platform === "linux" ? [] : LINUX_HOST_SPECS),
    ],
    testTimeout: 60_000,
    hookTimeout: 60_000,
  },
});
