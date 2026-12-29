import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

export default defineConfig({
    plugins: [react()],
    test: {
        environment: "jsdom",
        setupFiles: ["./src/test/setup.ts"],
        restoreMocks: true,
        // Cap worker parallelism: unbounded workers on shared CI runners
        // starve CPU and make antd modal tests 4-5x slower (Settings
        // suite exceeded 15s per test there). 2 threads keep the suite
        // fast and stable.
        pool: "threads",
        poolOptions: { threads: { minThreads: 1, maxThreads: 2 } },
        testTimeout: 15000,
    },
});
