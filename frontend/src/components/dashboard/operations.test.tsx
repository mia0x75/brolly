import assert from "node:assert/strict";
import { test } from "node:test";
import {
  type QueryClient,
  QueryClientProvider,
  QueryObserver,
  onlineManager,
  useQueryClient,
} from "@tanstack/react-query";
import { Window } from "happy-dom";
import { act } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { QueryProvider } from "~/components/query-provider";
import { type LogEntry } from "~/lib/api-types";

test(
  "purging refreshes logs after success or partial failure and never queues an offline confirmation",
  { timeout: 25_000 },
  async () => {
    const window = new Window({ url: "https://localhost/" });
    const globals = {
      window,
      document: window.document,
      navigator: window.navigator,
      HTMLElement: window.HTMLElement,
      HTMLFormElement: window.HTMLFormElement,
      HTMLInputElement: window.HTMLInputElement,
      HTMLButtonElement: window.HTMLButtonElement,
      HTMLSelectElement: window.HTMLSelectElement,
      HTMLTextAreaElement: window.HTMLTextAreaElement,
      Element: window.Element,
      Node: window.Node,
      NodeFilter: window.NodeFilter,
      DocumentFragment: window.DocumentFragment,
      MutationObserver: window.MutationObserver,
      CustomEvent: window.CustomEvent,
      Event: window.Event,
      EventTarget: window.EventTarget,
      getComputedStyle: window.getComputedStyle.bind(window),
      requestAnimationFrame: window.requestAnimationFrame.bind(window),
      cancelAnimationFrame: window.cancelAnimationFrame.bind(window),
      IS_REACT_ACT_ENVIRONMENT: true,
    };
    const originals = new Map(
      Object.keys(globals).map((key) => [
        key,
        Object.getOwnPropertyDescriptor(globalThis, key),
      ]),
    );
    for (const [key, value] of Object.entries(globals)) {
      Object.defineProperty(globalThis, key, { configurable: true, value });
    }
    const originalFetch = globalThis.fetch;
    const { createRoot } = await import("react-dom/client");
    const { Operations } = await import("~/components/dashboard/operations");
    const { QueryLogs } =
      await import("~/components/dashboard/query-logs/query-logs");
    const { toast } = await import("sonner");
    let capturedClient: QueryClient | undefined;
    function CaptureClient() {
      capturedClient = useQueryClient();
      return null;
    }
    renderToStaticMarkup(
      <QueryProvider>
        <CaptureClient />
      </QueryProvider>,
    );
    assert.ok(capturedClient);
    const client = capturedClient;
    const container = window.document.createElement("div");
    window.document.body.append(container);
    const root = createRoot(
      container as unknown as Parameters<typeof createRoot>[0],
    );
    let purged = false;
    let logRequests = 0;
    const entry: LogEntry = {
      requestTs: "2026-01-01T00:00:00Z",
      clientIp: "192.0.2.1",
      clientName: null,
      durationMs: 10,
      reason: "RESOLVED",
      questionName: "deleted.example",
      responseType: "RESOLVED",
      questionType: "A",
    };
    const inactiveKey = [
      "query-logs",
      { search: "other.example", cursor: "page2" },
    ];
    const staleResponse = Promise.withResolvers<Response>();
    client.setQueryData(inactiveKey, { items: [entry], hasMore: false });
    globalThis.fetch = async (input, options) => {
      const url = String(input);
      if (url.startsWith("/api/logs/query?")) {
        logRequests++;
        return Response.json({ items: purged ? [] : [entry], hasMore: false });
      }
      if (url === "/api/stats/cleanup?months=1") {
        assert.equal(options?.method, "POST");
        purged = true;
        return Response.json({
          months: 1,
          queryLogsDeleted: 1,
          metricsDeleted: 0,
        });
      }
      throw new Error(`Unexpected request: ${url}`);
    };
    const successfulFetch = globalThis.fetch;
    const waitFor = async (check: () => boolean) => {
      for (let attempt = 0; attempt < 100; attempt++) {
        await act(async () => {
          await new Promise((resolve) => setTimeout(resolve, 20));
        });
        if (check()) return;
      }
      assert.fail("Timed out waiting for the dashboard to update");
    };
    const clickButton = async (label: string) => {
      const button = Array.from(
        window.document.querySelectorAll("button"),
      ).find(
        (button): button is InstanceType<typeof window.HTMLButtonElement> =>
          button.textContent?.trim() === label,
      );
      assert.ok(button, `Missing button: ${label}`);
      await act(async () => button.click());
    };
    try {
      await act(async () => {
        root.render(
          <QueryClientProvider client={client}>
            <Operations />
            <QueryLogs />
          </QueryClientProvider>,
        );
      });
      await waitFor(
        () => container.textContent?.includes("deleted.example") ?? false,
      );
      const auto = window.document.getElementById("auto-refresh");
      assert.ok(auto);
      await act(async () => {
        auto.dispatchEvent(new window.Event("click", { bubbles: true }));
      });
      assert.equal(auto.getAttribute("aria-checked"), "false");

      const requestsBeforePurge = logRequests;
      await clickButton("Purge Logs");
      await clickButton("Confirm");

      await waitFor(() => logRequests > requestsBeforePurge);
      await waitFor(() => !container.textContent?.includes("deleted.example"));
      assert.equal(client.getQueryState(inactiveKey)?.isInvalidated, true);
      assert.equal(auto.getAttribute("aria-checked"), "false");

      let staleSignal: AbortSignal | null | undefined;
      client.setQueryData(inactiveKey, { items: [entry], hasMore: false });
      client.setQueryData(["stats-snapshot"], null);
      globalThis.fetch = async (input, options) => {
        const url = String(input);
        if (url.startsWith("/api/logs/query?")) {
          logRequests++;
          if (!staleSignal) {
            staleSignal = options?.signal;
            return staleResponse.promise;
          }
          return Response.json({ items: [], hasMore: false });
        }
        assert.equal(url, "/api/stats/cleanup?months=1");
        assert.equal(options?.method, "POST");
        return Response.json(
          {
            months: 1,
            queryLogsDeleted: 1,
            metricsDeleted: 0,
            error: "Cleanup stopped after removing expired query logs.",
          },
          { status: 500 },
        );
      };
      const staleRead = client.refetchQueries({
        queryKey: ["query-logs"],
        type: "active",
      });
      await waitFor(() => Boolean(staleSignal));
      await clickButton("Purge Logs");
      await clickButton("Confirm");
      await waitFor(() => !client.isMutating());
      assert.equal(staleSignal?.aborted, true);
      assert.equal(client.getQueryState(inactiveKey)?.isInvalidated, true);
      assert.equal(
        client.getQueryState(["stats-snapshot"])?.isInvalidated,
        true,
      );
      staleResponse.resolve(Response.json({ items: [entry], hasMore: false }));
      await act(async () => {
        await staleRead;
      });
      await waitFor(() => !container.textContent?.includes("deleted.example"));
      globalThis.fetch = successfulFetch;

      const realDate = globalThis.Date;
      try {
        for (const now of [
          new realDate("2026-03-01T00:30:00Z"),
          new realDate("2024-03-31T12:00:00Z"),
        ]) {
          globalThis.Date = new Proxy(realDate, {
            construct(target, args) {
              return Reflect.construct(
                target,
                args.length ? args : [now.getTime()],
              );
            },
          });
          await clickButton("Purge Logs");
          await clickButton("Confirm");
          const progress = toast
            .getHistory()
            .findLast((item) => "type" in item && item.type === "loading");
          assert.ok(progress && "description" in progress);
          assert.equal(
            progress.description,
            "Keeping the last 1 calendar month of history.",
          );
          await waitFor(() => !client.isMutating());
        }
        await waitFor(() =>
          toast
            .getHistory()
            .some(
              (item) => "title" in item && item.title === "Cleanup complete",
            ),
        );
        const result = toast
          .getHistory()
          .findLast(
            (item) => "title" in item && item.title === "Cleanup complete",
          );
        assert.ok(result && "description" in result);
        assert.notEqual(typeof result.description, "function");
        const summary = renderToStaticMarkup(
          <>{typeof result.description !== "function" && result.description}</>,
        );
        assert.match(summary, /keeping the last 1 calendar month of history\./);
        assert.doesNotMatch(summary, /older than/);
      } finally {
        globalThis.Date = realDate;
      }

      for (const status of [200, 500]) {
        const secondCleanup = Promise.withResolvers<Response>();
        let cleanupRequests = 0;
        globalThis.fetch = async (input, options) => {
          if (String(input).startsWith("/api/logs/query?")) {
            return successfulFetch(input, options);
          }
          assert.equal(String(input), "/api/stats/cleanup?months=1");
          assert.equal(options?.method, "POST");
          cleanupRequests++;
          return cleanupRequests === 1
            ? Response.json({
                months: 1,
                queryLogsDeleted: 1,
                metricsDeleted: 0,
              })
            : secondCleanup.promise;
        };
        const historyStart = toast.getHistory().length;
        const unrelated = toast.success("Other maintenance complete");
        try {
          await clickButton("Purge Logs");
          await clickButton("Confirm");
          await waitFor(() => !client.isMutating());
          await clickButton("Purge Logs");
          await clickButton("Confirm");
          await waitFor(
            () => cleanupRequests === 2 && client.isMutating() === 1,
          );
          const progressIds = toast
            .getHistory()
            .slice(historyStart)
            .filter((item) => "type" in item && item.type === "loading")
            .map((item) => item.id);
          assert.equal(progressIds.length, 2);
          const [first, second] = progressIds;
          assert.ok(first !== undefined && second !== undefined);
          await act(async () => {
            await new Promise((resolve) => setTimeout(resolve, 1600));
          });
          assert.equal(
            toast.getToasts().some((item) => item.id === first),
            false,
            "A finished cleanup must dismiss its own progress toast",
          );
          assert.ok(
            toast.getToasts().some((item) => item.id === second),
            "The next cleanup must keep its progress toast while pending",
          );
          assert.ok(toast.getToasts().some((item) => item.id === unrelated));
          await act(async () => {
            secondCleanup.resolve(
              Response.json(
                { months: 1, queryLogsDeleted: 1, metricsDeleted: 0 },
                { status },
              ),
            );
          });
          await waitFor(() => !client.isMutating());
          await waitFor(() =>
            toast.getToasts().every((item) => !progressIds.includes(item.id)),
          );
          assert.ok(
            toast
              .getHistory()
              .slice(historyStart)
              .some(
                (item) =>
                  "title" in item &&
                  item.title ===
                    (status === 200
                      ? "Cleanup complete"
                      : "Failed to clean up history"),
              ),
          );
        } finally {
          await act(async () => {
            secondCleanup.resolve(
              Response.json({
                months: 1,
                queryLogsDeleted: 1,
                metricsDeleted: 0,
              }),
            );
          });
        }
      }

      const attemptedOnline: boolean[] = [];
      globalThis.fetch = async (input, options) => {
        if (String(input).startsWith("/api/logs/query?")) {
          return Response.json({ items: [], hasMore: false });
        }
        assert.equal(String(input), "/api/stats/cleanup?months=1");
        assert.equal(options?.method, "POST");
        attemptedOnline.push(onlineManager.isOnline());
        throw new TypeError("Offline");
      };
      onlineManager.setOnline(false);
      await clickButton("Purge Logs");
      await clickButton("Confirm");
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 20));
      });
      const pendingWhileOffline = client.isMutating();
      onlineManager.setOnline(true);
      await waitFor(() => !client.isMutating());
      assert.equal(
        pendingWhileOffline,
        0,
        "offline purge must fail immediately",
      );
      assert.deepEqual(
        attemptedOnline,
        [false],
        "never queue or retry a purge",
      );

      let pendingSignal: AbortSignal | null | undefined;
      globalThis.fetch = (_input, options) => {
        pendingSignal = options?.signal;
        return new Promise((_resolve, reject) => {
          pendingSignal?.addEventListener("abort", () => {
            reject(new DOMException("Aborted", "AbortError"));
          });
        });
      };
      const pending = client.refetchQueries({
        queryKey: ["query-logs"],
        type: "active",
      });
      assert.ok(pendingSignal);
      assert.equal(pendingSignal.aborted, false);
      await act(async () => {
        root.render(<QueryClientProvider client={client} />);
      });
      assert.equal(pendingSignal.aborted, true);
      await pending;
    } finally {
      staleResponse.resolve(Response.json({ items: [], hasMore: false }));
      await act(async () => {
        toast.dismiss();
        root.unmount();
      });
      client.clear();
      onlineManager.setOnline(true);
      globalThis.fetch = originalFetch;
      await window.happyDOM.close();
      for (const [key, descriptor] of originals) {
        if (descriptor) Object.defineProperty(globalThis, key, descriptor);
        else Reflect.deleteProperty(globalThis, key);
      }
    }
  },
);

for (const scenario of [
  { operation: "refresh", cached: false },
  { operation: "purge", cached: false },
  { operation: "partial purge", cached: false },
  { operation: "refresh", cached: true },
  { operation: "clear cache", cached: false },
  { operation: "clear cache", cached: true },
  { operation: "reload lists", cached: false },
  { operation: "reload lists", cached: true },
  { operation: "failed clear cache", cached: false },
  { operation: "failed reload lists", cached: false },
  { operation: "failed reload lists", cached: true },
] as const) {
  test(`${scenario.operation} ${scenario.operation === "failed clear cache" ? "keeps" : "replaces"} an in-flight ${scenario.cached ? "cached" : "first"} statistics response`, async () => {
    const failed = scenario.operation.startsWith("failed");
    const clearsCache = scenario.operation.includes("cache");
    const reloadsLists = scenario.operation.includes("lists");
    const replacesStatistics = !failed || reloadsLists;
    const window = new Window({ url: "https://localhost/" });
    const globals = {
      window,
      document: window.document,
      navigator: window.navigator,
      HTMLElement: window.HTMLElement,
      HTMLInputElement: window.HTMLInputElement,
      HTMLButtonElement: window.HTMLButtonElement,
      Element: window.Element,
      Node: window.Node,
      NodeFilter: window.NodeFilter,
      DocumentFragment: window.DocumentFragment,
      MutationObserver: window.MutationObserver,
      CustomEvent: window.CustomEvent,
      Event: window.Event,
      EventTarget: window.EventTarget,
      getComputedStyle: window.getComputedStyle.bind(window),
      requestAnimationFrame: window.requestAnimationFrame.bind(window),
      cancelAnimationFrame: window.cancelAnimationFrame.bind(window),
      IS_REACT_ACT_ENVIRONMENT: true,
    };
    const originals = new Map(
      Object.keys(globals).map((key) => [
        key,
        Object.getOwnPropertyDescriptor(globalThis, key),
      ]),
    );
    for (const [key, value] of Object.entries(globals)) {
      Object.defineProperty(globalThis, key, { configurable: true, value });
    }
    const originalFetch = globalThis.fetch;
    const { createRoot } = await import("react-dom/client");
    const { Operations } = await import("~/components/dashboard/operations");
    const { StatisticsOverview } =
      await import("~/components/dashboard/statistics/statistics-overview");
    const { toast } = await import("sonner");
    let capturedClient: QueryClient | undefined;
    function CaptureClient() {
      capturedClient = useQueryClient();
      return null;
    }
    renderToStaticMarkup(
      <QueryProvider>
        <CaptureClient />
      </QueryProvider>,
    );
    assert.ok(capturedClient);
    const client = capturedClient;
    const container = globalThis.document.createElement("div");
    globalThis.document.body.append(container);
    const root = createRoot(container);
    const staleSummary = Promise.withResolvers<Response>();
    const summary = {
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
    };
    const listed = { denylistGroups: 0, listedDomains: 0, allowlistDomains: 0 };
    let allowlistDomains = 0;
    let totalQueries = 42;
    const snapshotSignals: (AbortSignal | null | undefined)[] = [];
    let summaryRequests = 0;
    let mutationRequests = 0;
    const relatedQueries = [
      ["queries-over-time", "24h", "none", ""],
      ["top-list", "domains", "24h"],
      ["search-domains", "24h", "example"],
      ["search-clients", "24h", "example"],
      ...(reloadsLists ? [["blocking-status"]] : []),
    ].map((queryKey) => {
      const stale = Promise.withResolvers<number>();
      let requests = 0;
      let staleSignal: AbortSignal | undefined;
      if (scenario.cached) client.setQueryData(queryKey, 10);
      client.setQueryData([queryKey[0], "inactive"], 10);
      const observer = new QueryObserver(client, {
        queryKey,
        staleTime: 0,
        queryFn: ({ signal }) => {
          requests++;
          if (requests === 1) {
            staleSignal = signal;
            return stale.promise;
          }
          return Promise.resolve(totalQueries);
        },
      });
      const unsubscribe = observer.subscribe(() => {});
      return { queryKey, stale, unsubscribe, signal: () => staleSignal };
    });
    globalThis.fetch = async (input, options) => {
      const url = String(input);
      if (url === "/api/stats/summary") {
        summaryRequests++;
        if (summaryRequests === 1) {
          snapshotSignals.push(options?.signal);
          return staleSummary.promise;
        }
        return Response.json({
          ...summary,
          totalQueries,
          forwarded: totalQueries,
        });
      }
      if (url === "/api/stats/lists") {
        if (summaryRequests === 1) snapshotSignals.push(options?.signal);
        return Response.json({ ...listed, allowlistDomains });
      }
      assert.equal(options?.method, "POST");
      assert.equal(
        url,
        scenario.operation === "refresh"
          ? "/api/stats/refresh"
          : clearsCache
            ? "/api/cache/flush"
            : reloadsLists
              ? "/api/lists/refresh"
              : "/api/stats/cleanup?months=1",
      );
      mutationRequests++;
      if (!failed) totalQueries = 200;
      if (reloadsLists) allowlistDomains = 200;
      return Response.json(
        { months: 1, queryLogsDeleted: 1, metricsDeleted: 0 },
        {
          status: failed || scenario.operation === "partial purge" ? 500 : 200,
        },
      );
    };
    const waitFor = async (check: () => boolean) => {
      for (let attempt = 0; attempt < 100; attempt++) {
        await act(async () => {
          await new Promise((resolve) => setTimeout(resolve, 10));
        });
        if (check()) return;
      }
      assert.fail("Timed out waiting for statistics to settle");
    };
    const clickButton = async (label: string) => {
      const button = Array.from(
        window.document.querySelectorAll("button"),
      ).find((button) => button.textContent?.trim() === label);
      assert.ok(button, `Missing button: ${label}`);
      await waitFor(() => !button.disabled);
      await act(async () => button.click());
    };
    try {
      if (scenario.cached) {
        client.setQueryData(["stats-snapshot"], {
          summary: { ...summary, ...listed, totalQueries: 10 },
        });
        await client.invalidateQueries({ queryKey: ["stats-snapshot"] });
      }
      await act(async () => {
        root.render(
          <QueryClientProvider client={client}>
            <Operations />
            <StatisticsOverview />
          </QueryClientProvider>,
        );
      });
      await waitFor(() => summaryRequests === 1);
      const initialNotices = toast.getHistory().length;
      if (scenario.operation === "refresh") {
        await clickButton("Refresh Stats");
      } else if (clearsCache) {
        await clickButton("Clear DNS Cache");
      } else if (reloadsLists) {
        await clickButton("Reload Lists");
      } else {
        await clickButton("Purge Logs");
        await clickButton("Confirm");
      }
      await waitFor(() => !client.isMutating());
      assert.equal(totalQueries, failed ? 42 : 200);
      assert.equal(snapshotSignals.length, 2);
      for (const signal of snapshotSignals)
        assert.equal(signal?.aborted, replacesStatistics);
      await act(async () => {
        staleSummary.resolve(Response.json(summary));
        for (const query of relatedQueries) query.stale.resolve(42);
      });
      await waitFor(() => client.isFetching() === 0);
      assert.equal(
        client.getQueryData<{ summary: { totalQueries: number } }>([
          "stats-snapshot",
        ])?.summary.totalQueries,
        failed ? 42 : 200,
      );
      assert.match(container.textContent ?? "", failed ? /42/ : /200/);
      if (!failed || !reloadsLists) {
        assert.doesNotMatch(container.textContent ?? "", failed ? /200/ : /42/);
      }
      assert.equal(summaryRequests, replacesStatistics ? 2 : 1);
      if (reloadsLists) {
        assert.equal(
          client.getQueryData<{ lists: { allowlistDomains: number } }>([
            "stats-snapshot",
          ])?.lists.allowlistDomains,
          200,
          "Reload feedback must recheck the current server list counts",
        );
        assert.match(container.textContent ?? "", /200 allowlisted/);
      }
      if (failed && reloadsLists) {
        assert.ok(
          toast
            .getHistory()
            .some(
              (item) =>
                "title" in item &&
                item.title === "Failed to reload blocking configuration",
            ),
        );
      }
      assert.equal(mutationRequests, 1, "maintenance mutations must not retry");
      for (const query of relatedQueries) {
        assert.equal(client.getQueryData(query.queryKey), failed ? 42 : 200);
        assert.equal(query.signal()?.aborted, replacesStatistics);
        assert.equal(
          client.getQueryState([query.queryKey[0], "inactive"])?.isInvalidated,
          replacesStatistics,
        );
      }
      if (scenario.operation === "refresh") {
        const success = "Statistics have been refreshed";
        assert.ok(
          toast
            .getHistory()
            .slice(initialNotices)
            .some((item) => "title" in item && item.title === success),
        );
        const start = toast.getHistory().length;
        const pending = Promise.withResolvers<Response>();
        let reads = 0;
        globalThis.fetch = async (input) => {
          if (String(input) !== "/api/stats/summary") return Response.json({});
          if (scenario.cached && ++reads === 1) return pending.promise;
          return Response.json({}, { status: 503 });
        };
        await clickButton("Refresh Stats");
        if (scenario.cached) {
          await waitFor(() => reads === 1);
          await clickButton("Clear DNS Cache");
          await waitFor(() => reads > 1);
          pending.resolve(Response.json(summary));
        }
        await waitFor(() => !client.isMutating());
        const notices = toast.getHistory().slice(start);
        assert.ok(
          notices.some(
            (item) =>
              "title" in item && item.title === "Failed to refresh statistics",
          ),
        );
        assert.ok(
          !notices.some((item) => "title" in item && item.title === success),
        );
      }
      if (scenario.operation === "refresh" && !scenario.cached) {
        const attemptedOnline: boolean[] = [];
        globalThis.fetch = async (input, options) => {
          assert.equal(String(input), "/api/stats/refresh");
          assert.equal(options?.method, "POST");
          attemptedOnline.push(onlineManager.isOnline());
          throw new TypeError("Offline");
        };
        onlineManager.setOnline(false);
        await clickButton("Refresh Stats");
        await waitFor(() => !client.isMutating());
        onlineManager.setOnline(true);
        await act(async () => {
          await new Promise((resolve) => setTimeout(resolve, 20));
        });
        assert.deepEqual(
          attemptedOnline,
          [false],
          "never queue or retry refresh",
        );
      }
    } finally {
      staleSummary.resolve(Response.json(summary));
      for (const query of relatedQueries) {
        query.stale.resolve(42);
        query.unsubscribe();
      }
      await act(async () => {
        toast.dismiss();
        root.unmount();
      });
      client.clear();
      onlineManager.setOnline(true);
      globalThis.fetch = originalFetch;
      await window.happyDOM.close();
      for (const [key, descriptor] of originals) {
        if (descriptor) Object.defineProperty(globalThis, key, descriptor);
        else Reflect.deleteProperty(globalThis, key);
      }
    }
  });
}
