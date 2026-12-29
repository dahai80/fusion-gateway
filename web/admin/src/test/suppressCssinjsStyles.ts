// jsdom resolves window.getComputedStyle by scanning every CSS rule of
// every stylesheet against the element. antd v5 (cssinjs) injects ~2000+
// generated rules per rendered page, and dom-accessibility-api (used by
// getByRole/findByText name matching) plus rc-motion call getComputedStyle
// per element. The result is tens of seconds of nwsapi selector matching
// per query on CI (Settings.test.tsx catalog tests timed out at 15s).
// Real browsers index rules; jsdom does not. The application under test
// never asserts on generated stylesheets, so we blank out the content of
// <style> elements: they stay attached (cssinjs cleanup via removeChild
// keeps working) but register zero rules. Inline styles are untouched,
// so component behavior (visibility, motion fallback) is preserved.
export function suppressCssinjsStyles(): void {
    const styleProto = HTMLStyleElement.prototype;
    for (const [proto, prop] of [
        [Element.prototype, "innerHTML"],
        [Node.prototype, "textContent"],
    ] as const) {
        const desc = Object.getOwnPropertyDescriptor(proto, prop);
        if (desc && desc.set) {
            Object.defineProperty(styleProto, prop, {
                ...desc,
                set() {
                    // Intentionally discards generated CSS to keep jsdom sheets empty.
                },
            });
        }
    }
    const originalAppend = styleProto.appendChild;
    styleProto.appendChild = function (this: HTMLStyleElement, node: Node): Node {
        if (node.nodeType === Node.TEXT_NODE) {
            return node;
        }
        return originalAppend.call(this, node);
    } as typeof styleProto.appendChild;
}
