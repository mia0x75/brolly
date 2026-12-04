import assert from "node:assert/strict";
import { test } from "node:test";
import { Window } from "happy-dom";
import { act, useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { type QueryLogFilter } from "~/components/dashboard/query-logs/query-log-filter-combobox";

test("filter preserves modified shortcuts and IME while plain typing replaces it", async () => {
  const browser = new Window({ url: "https://localhost/" });
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    HTMLElement: browser.HTMLElement,
    HTMLInputElement: browser.HTMLInputElement,
    HTMLButtonElement: browser.HTMLButtonElement,
    DocumentFragment: browser.DocumentFragment,
    NodeFilter: browser.NodeFilter,
    CustomEvent: browser.CustomEvent,
    KeyboardEvent: browser.KeyboardEvent,
    Element: browser.Element,
    Node: browser.Node,
    MutationObserver: browser.MutationObserver,
    ResizeObserver: browser.ResizeObserver,
    getComputedStyle: browser.getComputedStyle.bind(browser),
    requestAnimationFrame: browser.requestAnimationFrame.bind(browser),
    cancelAnimationFrame: browser.cancelAnimationFrame.bind(browser),
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const saved = new Map<string, PropertyDescriptor | undefined>();
  for (const [name, value] of Object.entries(globals)) {
    saved.set(name, Object.getOwnPropertyDescriptor(globalThis, name));
    Object.defineProperty(globalThis, name, { configurable: true, value });
  }
  const { createRoot } = await import("react-dom/client");
  const { QueryLogFilterCombobox } =
    await import("~/components/dashboard/query-logs/query-log-filter-combobox");
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const container = browser.document.createElement("div");
  browser.document.body.append(container);
  const root = createRoot(
    container as unknown as Parameters<typeof createRoot>[0],
  );
  const selected = { type: "domain" as const, value: "example.test" };
  const changes: unknown[] = [];
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => Response.json([]);
  function FilterHarness() {
    const [value, setValue] = useState<QueryLogFilter>(selected);
    return (
      <QueryLogFilterCombobox
        value={value}
        onChange={(next) => {
          changes.push(next);
          setValue(next);
        }}
      />
    );
  }
  try {
    await act(async () =>
      root.render(
        <QueryClientProvider client={client}>
          <FilterHarness />
        </QueryClientProvider>,
      ),
    );
    const input = container.querySelector("input");
    assert.ok(input);
    for (const init of [
      { key: "a", ctrlKey: true },
      { key: "c", metaKey: true },
      { key: "v", ctrlKey: true },
      { key: "ArrowLeft", altKey: true },
      { key: "Enter", isComposing: true },
      { key: "Enter", keyCode: 229 },
    ]) {
      const event = new browser.KeyboardEvent("keydown", {
        ...init,
        bubbles: true,
        cancelable: true,
      });
      await act(async () => {
        input.dispatchEvent(event);
      });
      assert.equal(event.defaultPrevented, false, JSON.stringify(init));
      assert.deepEqual(changes, []);
      assert.equal(input.value, "Domain: example.test");
    }
    await act(async () => {
      input.dispatchEvent(
        new browser.KeyboardEvent("keydown", {
          key: "x",
          bubbles: true,
          cancelable: true,
        }),
      );
    });
    assert.deepEqual(changes, [null]);
    assert.equal(input.value, "x");
    await act(async () =>
      root.render(
        <QueryClientProvider client={client}>
          <FilterHarness key="paste" />
        </QueryClientProvider>,
      ),
    );
    changes.length = 0;
    const selectedInput = container.querySelector("input");
    assert.ok(selectedInput);
    const setter = Object.getOwnPropertyDescriptor(
      browser.HTMLInputElement.prototype,
      "value",
    )?.set;
    assert.ok(setter);
    await act(async () => {
      selectedInput.setSelectionRange(0, selectedInput.value.length);
      setter.call(selectedInput, "new.example.test");
      selectedInput.dispatchEvent(
        new browser.Event("input", { bubbles: true }),
      );
    });
    assert.deepEqual(changes, [null]);
    assert.equal(selectedInput.value, "new.example.test");
  } finally {
    await act(async () => root.unmount());
    client.clear();
    globalThis.fetch = originalFetch;
    await browser.happyDOM.close();
    for (const [name, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor);
      else Reflect.deleteProperty(globalThis, name);
    }
  }
});
