import assert from "node:assert/strict";
import { test } from "node:test";
import { renderToStaticMarkup } from "react-dom/server";
import { BarChart3 } from "lucide-react";
import { Window } from "happy-dom";
import { RankedTopList } from "~/components/dashboard/statistics/ranked-top-list";

for (const filter of ["all", "blocked"] as const) {
  test(`${filter} ranking metrics are readable without hovering`, async () => {
    const browser = new Window();
    try {
      browser.document.body.innerHTML = renderToStaticMarkup(
        <RankedTopList
          title="Top domains"
          description="Query activity"
          icon={BarChart3}
          items={[
            {
              name: "example.test",
              count: filter === "all" ? 100 : 25,
              total: 100,
              blocked: 25,
              percentage: 10,
            },
          ]}
          isLoading={false}
          filter={filter}
          onFilterChange={() => {}}
          limit={10}
        />,
      );
      const text = browser.document.body.textContent ?? "";
      assert.match(text, /Blocked: 25 \(25\.0%\)/);
      assert.match(
        text,
        filter === "blocked"
          ? /10\.0% of all blocked queries/
          : /10\.0% of all queries/,
      );
    } finally {
      await browser.happyDOM.close();
    }
  });
}
