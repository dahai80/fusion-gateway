import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

export default defineConfig({
    plugins: [react()],
    test: {
        environment: "jsdom",
        setupFiles: ["./src/test/setup.ts"],
        restoreMocks: true,
        // antd modal + table tests run 4-5x slower on CI runners than
        // locally and blow past the 5s default (Settings suite reached
        // 13.8s per test there). Keep CI green without per-test caps.
        testTimeout: 15000,
    },
});
