import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Window } from "happy-dom";
import { act } from "react";
import { useFilterSuggestions } from "~/hooks/use-filter-suggestions";

test("suggestion requests abort on unmount and explicit cancellation", async () => {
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
  globalThis.fetch = (input, options) => {
    requests.set(String(input), options?.signal);
    return new Promise((_resolve, reject) => {
      options?.signal?.addEventListener("abort", () => {
        reject(new DOMException("Aborted", "AbortError"));
      });
    });
  };
  const { createRoot } = await import("react-dom/client");
  const root = createRoot(globalThis.document.createElement("div"));
  function Suggestions({ search }: { search: string }) {
    useFilterSuggestions(search);
    return null;
  }
  try {
    for (const search of ["", "example"]) {
      for (const cancel of [false, true]) {
        await act(async () =>
          root.render(
            <QueryClientProvider client={client}>
              <Suggestions search={search} />
            </QueryClientProvider>,
          ),
        );
        const prefix = search ? "search" : "top";
        assert.deepEqual([...requests.keys()].sort(), [
          `/api/stats/${prefix}_clients?range=24h&${search ? "query=example&limit=10" : "limit=50"}`,
          `/api/stats/${prefix}_domains?range=24h&${search ? "query=example&limit=10" : "limit=50"}`,
        ]);
        for (const signal of requests.values()) {
          assert.ok(signal);
          assert.equal(signal.aborted, false);
        }
        await act(async () => {
          if (cancel) await client.cancelQueries();
          else root.render(null);
        });
        for (const signal of requests.values())
          assert.equal(signal?.aborted, true);
        await act(async () => root.render(null));
        requests.clear();
        client.clear();
      }
    }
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
