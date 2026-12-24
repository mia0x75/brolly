import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { Window } from "happy-dom";
import { act } from "react";
import { StatisticsOverview } from "~/components/dashboard/statistics/statistics-overview";
import { fetchStatsSnapshot } from "~/lib/api";

for (const unavailable of [false, true]) {
  test(`list statistics render ${unavailable ? "unavailable" : "real zeros"} while preserving summary cards`, async () => {
    const originalFetch = globalThis.fetch;
    const browser = new Window();
    const client = new QueryClient();
    globalThis.fetch = async (input) => {
      if (String(input) === "/api/stats/summary") {
        return Response.json({
          totalQueries: 42,
          blocked: 0,
          blockedPercentage: 0,
          dropped: 0,
          errors: 0,
          avgResponseMs: 12,
          cacheHitRate: 0.5,
          cacheEntries: 8,
        });
      }
      return unavailable
        ? Response.json({ error: "unavailable" }, { status: 503 })
        : Response.json({
            denylistGroups: 0,
            listedDomains: 0,
            allowlistDomains: 0,
          });
    };
    try {
      client.setQueryData(["stats-snapshot"], await fetchStatsSnapshot());
      browser.document.body.innerHTML = renderToStaticMarkup(
        <QueryClientProvider client={client}>
          <StatisticsOverview />
        </QueryClientProvider>,
      );
      const cards = [
        ...browser.document.querySelectorAll('[data-slot="card"]'),
      ];
      assert.equal(cards.length, 4);
      assert.match(cards[0]?.textContent ?? "", /Total Queries42/);
      const listed = cards[3]?.textContent ?? "";
      assert.match(listed, /Listed Domains/);
      if (unavailable) {
        assert.match(listed, /Unavailable/);
        assert.match(listed, /List statistics are unavailable/);
        assert.doesNotMatch(listed, /0 deny groups|0 allowlisted/);
      } else {
        assert.match(listed, /Listed Domains0/);
        assert.match(listed, /0 deny groups · 0 allowlisted/);
        assert.doesNotMatch(listed, /Unavailable/);
      }
    } finally {
      client.clear();
      globalThis.fetch = originalFetch;
      await browser.happyDOM.close();
    }
  });
}

for (const cached of [false, true]) {
  test(`summary failure ${cached ? "marks retained figures as old" : "shows an initial error"} and retries`, async () => {
    const browser = new Window({ url: "https://localhost/" });
    const globals = {
      window: browser,
      document: browser.document,
      navigator: browser.navigator,
      EventTarget: browser.EventTarget,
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
    let failed = false;
    globalThis.fetch = async (input) => {
      if (String(input) === "/api/stats/summary") {
        return failed
          ? new Response(null, { status: 503 })
          : Response.json({
              totalQueries: 42,
              blocked: 0,
              blockedPercentage: 0,
              cached: 0,
              forwarded: 42,
              filtered: 0,
              local: 0,
              errors: 0,
              other: 0,
              dropped: 0,
              cacheHitRate: 0,
              avgResponseMs: 1,
              cacheEntries: 0,
            });
      }
      return Response.json({
        denylistGroups: 1,
        listedDomains: 10,
        allowlistDomains: 0,
      });
    };
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    });
    if (cached)
      client.setQueryData(["stats-snapshot"], await fetchStatsSnapshot());
    failed = true;
    const { createRoot } = await import("react-dom/client");
    const container = globalThis.document.createElement("div");
    const root = createRoot(container);
    const settle = async () =>
      act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 20));
      });
    try {
      await act(async () =>
        root.render(
          <QueryClientProvider client={client}>
            <StatisticsOverview />
          </QueryClientProvider>,
        ),
      );
      if (cached)
        await act(async () => {
          await client.invalidateQueries({ queryKey: ["stats-snapshot"] });
        });
      await settle();
      const notice = container.querySelector('[role="status"]');
      assert.ok(notice, "A failed summary read must remain visible");
      assert.match(notice.textContent ?? "", /Unable to load statistics/);
      if (cached) {
        assert.match(notice.textContent ?? "", /last loaded/);
        assert.match(container.textContent ?? "", /Total Queries42/);
      }
      const retry = container.querySelector("button");
      assert.ok(retry);
      failed = false;
      await act(async () => retry.click());
      await settle();
      assert.equal(container.querySelector('[role="status"]'), null);
      assert.match(container.textContent ?? "", /Total Queries42/);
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
}
