import assert from "node:assert/strict";
import { test } from "node:test";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Window } from "happy-dom";

test("delayed empty results identify the submitted domain and record type", async () => {
  const browser = new Window({ url: "https://localhost/" });
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    HTMLElement: browser.HTMLElement,
    HTMLInputElement: browser.HTMLInputElement,
    HTMLFormElement: browser.HTMLFormElement,
    HTMLSelectElement: browser.HTMLSelectElement,
    HTMLButtonElement: browser.HTMLButtonElement,
    DocumentFragment: browser.DocumentFragment,
    MutationObserver: browser.MutationObserver,
    ResizeObserver: browser.ResizeObserver,
    Element: browser.Element,
    Node: browser.Node,
    CustomEvent: browser.CustomEvent,
    Event: browser.Event,
    EventTarget: browser.EventTarget,
    getComputedStyle: browser.getComputedStyle.bind(browser),
    requestAnimationFrame: browser.requestAnimationFrame.bind(browser),
    cancelAnimationFrame: browser.cancelAnimationFrame.bind(browser),
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const saved = new Map(
    Object.keys(globals).map((key) => [
      key,
      Object.getOwnPropertyDescriptor(globalThis, key),
    ]),
  );
  for (const [key, value] of Object.entries(globals)) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  const originalFetch = globalThis.fetch;
  const pending = Promise.withResolvers<Response>();
  let submitted: unknown;
  globalThis.fetch = async (_input, options) => {
    submitted = JSON.parse(String(options?.body));
    return pending.promise;
  };
  const { createRoot } = await import("react-dom/client");
  const { QueryTool } = await import("~/components/dashboard/query-tool");
  const client = new QueryClient({
    defaultOptions: { mutations: { retry: false } },
  });
  const container = globalThis.document.createElement("div");
  globalThis.document.body.append(container);
  const root = createRoot(container);
  const response = {
    responseType: "RESOLVED",
    reason: "RESOLVED",
    response: "",
    returnCode: "NXDOMAIN",
    answers: [],
  };
  try {
    await act(async () =>
      root.render(
        <QueryClientProvider client={client}>
          <QueryTool />
        </QueryClientProvider>,
      ),
    );
    const input = container.querySelector("input");
    const form = container.querySelector("form");
    assert.ok(input && form);
    const setter = Object.getOwnPropertyDescriptor(
      browser.HTMLInputElement.prototype,
      "value",
    )?.set;
    assert.ok(setter);
    await act(async () => {
      setter.call(input, "old.example.test");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () =>
      form.dispatchEvent(
        new Event("submit", { bubbles: true, cancelable: true }),
      ),
    );
    assert.deepEqual(submitted, { query: "old.example.test", type: "A" });
    await act(async () => {
      setter.call(input, "new.example.test");
      input.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const typeButton = container.querySelector(
      'button[aria-label="DNS record type"]',
    );
    assert.ok(typeButton instanceof HTMLButtonElement);
    await act(async () => typeButton.click());
    const option = Array.from(
      globalThis.document.querySelectorAll('[role="option"]'),
    ).find((node) => node.textContent === "AAAA");
    assert.ok(option instanceof HTMLElement);
    await act(async () => option.click());
    await act(async () => pending.resolve(Response.json(response)));
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.equal(input.value, "new.example.test");
    assert.equal(typeButton.textContent, "AAAA");
    const result = container.querySelector('section[aria-live="polite"]');
    assert.ok(result);
    assert.match(result.textContent ?? "", /old\.example\.test/);
    assert.ok(
      Array.from(result.querySelectorAll("p")).some(
        (node) => node.textContent === "old.example.test · A",
      ),
    );
    assert.doesNotMatch(result.textContent ?? "", /new\.example\.test|AAAA/);
    assert.match(result.textContent ?? "", /NXDOMAIN/);
  } finally {
    pending.resolve(Response.json(response));
    await act(async () => root.unmount());
    client.clear();
    container.remove();
    globalThis.fetch = originalFetch;
    await browser.happyDOM.close();
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else Reflect.deleteProperty(globalThis, key);
    }
  }
});
