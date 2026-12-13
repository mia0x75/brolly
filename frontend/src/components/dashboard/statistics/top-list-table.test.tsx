import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Window } from "happy-dom";
import { act } from "react";
import { useFilterSuggestions } from "~/hooks/use-filter-suggestions";

function Suggestions({ range }: { range: "24h" | "7d" }) {
  useFilterSuggestions("", range);
  return null;
}

function ChartSuggestions() {
  useFilterSuggestions("", "7d", { domains: false });
  return null;
}

test("failed rankings show an error and retry can recover an empty result", async () => {
  const browser = new Window({ url: "https://localhost/" });
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    HTMLElement: browser.HTMLElement,
    Element: browser.Element,
    Node: browser.Node,
    MutationObserver: browser.MutationObserver,
    getComputedStyle: browser.getComputedStyle.bind(browser),
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const saved = new Map<string, PropertyDescriptor | undefined>();
  for (const [name, value] of Object.entries(globals)) {
    saved.set(name, Object.getOwnPropertyDescriptor(globalThis, name));
    Object.defineProperty(globalThis, name, { configurable: true, value });
  }
  const originalFetch = globalThis.fetch;
  const { createRoot } = await import("react-dom/client");
  const { TopListTable } = await import("./top-list-table");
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
    assert.fail("Timed out waiting for rankings");
  };
  try {
    await act(async () => {
      root.render(
        <QueryClientProvider client={client}>
          <TopListTable type="domains" range="24h" limit={10} />
        </QueryClientProvider>,
      );
    });
    await waitFor(
      () =>
        client.getQueryState(["top-list", "domains", "24h", "all"])?.status ===
        "error",
    );
    assert.match(container.textContent ?? "", /Unable to load rankings/);
    assert.doesNotMatch(container.textContent ?? "", /No data available/);
    const retry = Array.from(container.querySelectorAll("button")).find(
      (item) => item.textContent === "Retry",
    );
    assert.ok(retry);
    healthy = true;
    await act(async () => retry.click());
    await waitFor(
      () => container.textContent?.includes("No data available") ?? false,
    );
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

test("top tables abort obsolete range requests", async () => {
  const browser = new Window({ url: "https://localhost/" });
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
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
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const requests = new Map<string, AbortSignal | null | undefined>();
  let requestCount = 0;
  globalThis.fetch = (input, options) => {
    requestCount++;
    requests.set(String(input), options?.signal);
    return new Promise((_resolve, reject) => {
      options?.signal?.addEventListener("abort", () => {
        reject(new DOMException("Aborted", "AbortError"));
      });
    });
  };
  const { createRoot } = await import("react-dom/client");
  const { TopListTable } =
    await import("~/components/dashboard/statistics/top-list-table");
  const root = createRoot(globalThis.document.createElement("div"));
  try {
    for (const range of ["24h", "7d"] as const) {
      await act(async () =>
        root.render(
          <QueryClientProvider client={client}>
            <ChartSuggestions />
            <TopListTable type="domains" range={range} limit={5} />
            <TopListTable type="clients" range={range} limit={5} />
            <Suggestions range={range} />
          </QueryClientProvider>,
        ),
      );
    }
    assert.equal(requests.size, 4);
    assert.equal(requestCount, 4);
    for (const type of ["domains", "clients"]) {
      const obsolete = requests.get(
        `/api/stats/top_${type}?range=24h&limit=50`,
      );
      const current = requests.get(`/api/stats/top_${type}?range=7d&limit=50`);
      assert.ok(obsolete);
      assert.ok(current);
      assert.equal(obsolete.aborted, true);
      assert.equal(current.aborted, false);
    }
    await act(async () =>
      root.render(
        <QueryClientProvider client={client}>
          <ChartSuggestions />
          <TopListTable type="domains" range="30d" limit={5} />
          <TopListTable type="clients" range="30d" limit={5} />
        </QueryClientProvider>,
      ),
    );
    assert.equal(
      requests.get("/api/stats/top_domains?range=7d&limit=50")?.aborted,
      true,
    );
    assert.equal(
      requests.get("/api/stats/top_clients?range=7d&limit=50")?.aborted,
      false,
    );
    await act(async () => root.render(null));
    for (const signal of requests.values()) assert.equal(signal?.aborted, true);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    globalThis.fetch = originalFetch;
    await browser.happyDOM.close();
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else Reflect.deleteProperty(globalThis, key);
    }
  }
});
