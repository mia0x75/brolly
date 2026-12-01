import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { Window } from "happy-dom";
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
