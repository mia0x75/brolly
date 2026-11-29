import assert from "node:assert/strict";
import { test } from "node:test";
import { Window } from "happy-dom";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

test("failed trend requests show an error and retry recovers", async () => {
  const browser = new Window({ url: "https://localhost/" });
  browser.HTMLElement.prototype.getBoundingClientRect = () =>
    new browser.DOMRect(0, 0, 640, 250);
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    HTMLElement: browser.HTMLElement,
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
  const originalFetch = globalThis.fetch;
  const { createRoot } = await import("react-dom/client");
  const { QueriesOverTimeChart } =
    await import("~/components/dashboard/statistics/queries-over-time-chart");
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const container = browser.document.createElement("div");
  browser.document.body.append(container);
  const root = createRoot(
    container as unknown as Parameters<typeof createRoot>[0],
  );
  let healthy = false;
  globalThis.fetch = async () =>
    healthy ? Response.json([]) : Response.json({}, { status: 503 });
  const waitFor = async (check: () => boolean) => {
    for (let i = 0; i < 100; i++) {
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 10));
      });
      if (check()) return;
    }
    assert.fail("Timed out waiting for trend data");
  };
  try {
    await act(async () =>
      root.render(
        <QueryClientProvider client={client}>
          <QueriesOverTimeChart range="24h" onRangeChange={() => {}} />
        </QueryClientProvider>,
      ),
    );
    const key = ["queries-over-time", "24h", "none", ""];
    await waitFor(() => client.getQueryState(key)?.status === "error");
    assert.match(
      container.querySelector('[role="alert"]')?.textContent ?? "",
      /Unable to load query history/,
    );
    const retry = Array.from(container.querySelectorAll("button")).find(
      (item) => item.textContent === "Retry",
    );
    assert.ok(retry);
    healthy = true;
    await act(async () => retry.click());
    await waitFor(() => client.getQueryState(key)?.status === "success");
    assert.equal(container.querySelector('[role="alert"]'), null);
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

test("query trends default to a zero-safe log scale and can switch to linear", async () => {
  const browser = new Window({ url: "https://localhost/" });
  browser.HTMLElement.prototype.getBoundingClientRect = () =>
    new browser.DOMRect(0, 0, 640, 250);
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    HTMLElement: browser.HTMLElement,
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
  const originalFetch = globalThis.fetch;
  const { createRoot } = await import("react-dom/client");
  const { QueriesOverTimeChart } =
    await import("~/components/dashboard/statistics/queries-over-time-chart");
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const container = browser.document.createElement("div");
  browser.document.body.append(container);
  const root = createRoot(
    container as unknown as Parameters<typeof createRoot>[0],
  );
  globalThis.fetch = async () =>
    Response.json([
      {
        time: "2026-01-01T00:00:00Z",
        total: 0,
        blocked: 0,
        cached: 0,
      },
      {
        time: "2026-01-01T01:00:00Z",
        total: 1000,
        blocked: 100,
        cached: 50,
      },
    ]);
  const waitFor = async (check: () => boolean) => {
    for (let i = 0; i < 100; i++) {
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 10));
      });
      if (check()) return;
    }
    assert.fail("Timed out waiting for trend data");
  };
  try {
    await act(async () =>
      root.render(
        <QueryClientProvider client={client}>
          <QueriesOverTimeChart range="24h" onRangeChange={() => {}} />
        </QueryClientProvider>,
      ),
    );
    await waitFor(
      () => client.getQueryCache().getAll()[0]?.state.status === "success",
    );

    const button = (label: string) =>
      Array.from(container.querySelectorAll("button")).find(
        (item) => item.textContent === label,
      );
    const linear = button("Linear");
    const logarithmic = button("Log");
    assert.ok(linear);
    assert.ok(logarithmic);
    assert.equal(logarithmic.getAttribute("aria-pressed"), "true");
    assert.equal(linear.getAttribute("aria-pressed"), "false");
    assert.match(
      container.textContent ?? "",
      /Log scale reveals low-volume activity/,
    );

    await act(async () => linear.click());
    assert.equal(linear.getAttribute("aria-pressed"), "true");
    assert.equal(logarithmic.getAttribute("aria-pressed"), "false");
    assert.match(
      container.textContent ?? "",
      /DNS query volume and blocking activity/,
    );

    await act(async () => logarithmic.click());
    assert.equal(logarithmic.getAttribute("aria-pressed"), "true");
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
