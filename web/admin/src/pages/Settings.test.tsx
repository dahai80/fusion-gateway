import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import Settings from "./Settings";

// vi.mock factories are hoisted above imports, so every mock closure lives in
// vi.hoisted — plain consts here would hit the TDZ ("Cannot access ... before
// initialization") when the factory runs.
const h = vi.hoisted(() => ({
    getMock: vi.fn(),
    postMock: vi.fn(),
    putMock: vi.fn(),
}));

const routingConfig = {
    mode: "hybrid",
    default_model: "",
    token_threshold: 1000,
    output_input_ratio_threshold: 2,
    ratio_tiers_enabled: false,
    ratio_tiers_rules: [],
    token_tiers_enabled: false,
    token_tiers_rules: [],
    token_tiers_metric: "total",
    local_priority_enabled: false,
    max_system_memory_ratio: 0,
    max_mlx_memory_ratio: 0,
    max_concurrent: 0,
    circuit_breaker_enabled: false,
    fallback_enabled: false,
    fallback_cloud_default: "",
};

const catalog = [
    { type: "openai-compatible", purpose: "inference", default_base_url: "", discovery: "openai-models", editable_base_url: true, registered: true },
    { type: "deepseek", purpose: "inference", default_base_url: "https://api.deepseek.com", discovery: "none", editable_base_url: false, registered: true },
    { type: "openai", purpose: "inference", default_base_url: "https://api.openai.com", discovery: "openai-models", editable_base_url: false, registered: false },
];

const backends = [
    { name: "probe", type: "openai-compatible", base_url: "https://api.example.com", api_key: "sk-****abcd", timeout: "60s", enabled: true },
];

const getMock = h.getMock;
const postMock = h.postMock;
const putMock = h.putMock;

// restoreMocks: true (vitest.config) restores every mock after each test,
// so implementations must be re-applied in beforeEach, not at module scope.
beforeEach(() => {
    getMock.mockImplementation((url: string) => {
        if (url === "/config/routing") return Promise.resolve({ data: routingConfig });
        if (url === "/config/backends") return Promise.resolve({ data: backends });
        if (url === "/config/backends/catalog") return Promise.resolve({ data: { catalog } });
        return Promise.reject(new Error(`unexpected GET ${url}`));
    });
    postMock.mockImplementation((url: string) => {
        if (url === "/config/backends/probe/discover-models") {
            return Promise.resolve({ data: { discovered: true, unsupported: false, models: [{ id: "m1" }, { id: "m2" }], source: "upstream" } });
        }
        if (url === "/config/backends/probe/verify") {
            return Promise.resolve({ data: { healthy: true, model_count: 2, checked_at: "2026-12-23T12:00:00Z" } });
        }
        return Promise.reject(new Error(`unexpected POST ${url}`));
    });
    putMock.mockImplementation(() => Promise.resolve({ data: {} }));
});

vi.mock("../api/client", () => ({
    default: {
        get: h.getMock,
        post: h.postMock,
        put: h.putMock,
    },
}));

beforeEach(() => {
    getMock.mockClear();
    postMock.mockClear();
    putMock.mockClear();
});

const openBackendModal = async () => {
    render(<Settings />);
    await screen.findByText("probe");
    fireEvent.click(screen.getByRole("button", { name: /edit/i }));
    // "Base URL" matches both the table column header and the modal label.
    await screen.findAllByText("Base URL");
};

describe("Settings catalog-driven backend form", () => {
    it("shows provider purpose in the type select options", async () => {
        await openBackendModal();
        const typeSelect = document.querySelector(".ant-modal .ant-select .ant-select-selector");
        expect(typeSelect).not.toBeNull();
        fireEvent.mouseDown(typeSelect!);
        const purpose = await screen.findAllByText("inference");
        expect(purpose.length).toBeGreaterThan(0);
        // Value shows in the select input AND the open dropdown option.
        expect((await screen.findAllByText("openai-compatible")).length).toBeGreaterThan(0);
    });

    it("fills the models field with tagged discovered entries", async () => {
        await openBackendModal();
        fireEvent.click(await screen.findByText("Discover Models"));
        await waitFor(() => expect(postMock).toHaveBeenCalledWith("/config/backends/probe/discover-models"));
        // Selected value chip in the tags Select AND the discovered Tag row
        // both render the id.
        expect((await screen.findAllByText("m1")).length).toBeGreaterThan(0);
        expect((await screen.findAllByText("m2")).length).toBeGreaterThan(0);
    });

    it("hides discover and shows a hint for discovery:none types", async () => {
        render(<Settings />);
        await screen.findByText("probe");
        // Edit a deepseek backend directly: seed through form by editing row.
        // Simplest: switch the type select in the open modal to deepseek.
        fireEvent.click(screen.getByRole("button", { name: /edit/i }));
        await screen.findAllByText("Base URL");
        const typeSelect = document.querySelector(".ant-modal .ant-select .ant-select-selector");
        fireEvent.mouseDown(typeSelect!);
        await waitFor(() => {
            const opts = Array.from(document.querySelectorAll(".ant-select-item-option"));
            expect(opts.some(o => o.textContent?.includes("deepseek"))).toBe(true);
        });
        const deepseekOption = Array.from(document.querySelectorAll(".ant-select-item-option"))
            .find(o => o.textContent?.includes("deepseek"));
        fireEvent.click(deepseekOption!);
        expect(screen.queryByText("Discover Models")).not.toBeInTheDocument();
        expect(await screen.findByText(/model discovery unavailable for this provider/i)).toBeInTheDocument();
    });

    it("shows verify result badge and renders errors verbatim", async () => {
        render(<Settings />);
        await screen.findByText("probe");
        fireEvent.click(screen.getByRole("button", { name: /verify/i }));
        // waitFor re-queries each tick — the badge node is replaced by the
        // verifyingName setState re-render.
        await waitFor(() => expect(screen.getByText(/2 models/i)).toBeInTheDocument());
        await waitFor(() => expect(screen.getByText(/2026-12-23T12:00:00Z/i)).toBeInTheDocument());
    });

    it("create backend posts a name and only instantiable (registered) types", async () => {
        render(<Settings />);
        await screen.findByText("probe");
        fireEvent.click(screen.getByRole("button", { name: /add backend/i }));
        await screen.findAllByText("Base URL");
        const typeSelect = document.querySelector(".ant-modal .ant-select .ant-select-selector");
        fireEvent.mouseDown(typeSelect!);
        await waitFor(() => {
            const opts = Array.from(document.querySelectorAll(".ant-select-item-option"));
            // openai is registered:false — no factory can instantiate it, the
            // select must not offer it.
            expect(opts.some(o => o.textContent?.includes("openai-compatible"))).toBe(true);
            expect(opts.every(o => !(o.textContent?.includes("openai") && !o.textContent?.includes("compatible")))).toBe(true);
        });
        // close the dropdown by picking the already-selected type
        const ocOption = Array.from(document.querySelectorAll(".ant-select-item-option"))
            .find(o => o.textContent?.includes("openai-compatible"));
        fireEvent.click(ocOption!);
        const nameInput = await screen.findByPlaceholderText(/name/i);
        fireEvent.change(nameInput, { target: { value: "new-backend" } });
        const urlInputs = await screen.findAllByPlaceholderText("https://api.example.com/v1");
        fireEvent.change(urlInputs[urlInputs.length - 1], { target: { value: "https://api.new.com" } });
        fireEvent.click(screen.getByRole("button", { name: /^ok$/i }));
        await waitFor(() => expect(postMock).toHaveBeenCalledWith("/config/backends", expect.objectContaining({ name: "new-backend" })), { timeout: 3000 });
    }, 15000);

    it("renders verify error state with the API error text", async () => {
        postMock.mockImplementationOnce(((url: string) => {
            if (url === "/config/backends/probe/verify") {
                return Promise.resolve({ data: { healthy: false, model_count: 0, checked_at: "2026-12-23T12:00:00Z", error: "health check: connection refused" } });
            }
            return Promise.reject(new Error(`unexpected POST ${url}`));
        }) as never);
        render(<Settings />);
        await screen.findByText("probe");
        fireEvent.click(screen.getByRole("button", { name: /verify/i }));
        expect(await screen.findByText(/health check: connection refused/)).toBeInTheDocument();
    });
});
