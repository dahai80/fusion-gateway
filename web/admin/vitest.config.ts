import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

export default defineConfig({
    plugins: [react()],
    test: {
        environment: "jsdom",
        globals: true,
        setupFiles: ["./src/test-setup.ts"],
        // jsdom suites are memory-heavy; cap the thread pool.
        pool: "threads",
        poolOptions: { threads: { minThreads: 1, maxThreads: 2 } },
    },
});
