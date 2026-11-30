import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryObserver } from "@tanstack/react-query";
import {
  executeQuery,
  fetchDashboardConfig,
  fetchQueryLogs,
  fetchStatsSnapshot,
} from "~/lib/api";

test("dashboard configuration accepts supported chart scales", async () => {
  const originalFetch = globalThis.fetch;
  try {
    for (const scale of ["linear", "sqrt", "symlog"]) {
      globalThis.fetch = async (input) => {
        assert.equal(String(input), "/api/dashboard/config");
        return Response.json({ scaleAlgo: scale });
      };
      assert.deepEqual(await fetchDashboardConfig(), {
        scaleAlgo: scale,
      });
    }
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("dashboard configuration rejects invalid chart scales", async () => {
  const originalFetch = globalThis.fetch;
  try {
    for (const data of [null, [], {}, { scaleAlgo: "log" }, { scaleAlgo: 2 }]) {
      globalThis.fetch = async () => Response.json(data);
      await assert.rejects(
        fetchDashboardConfig(),
        /Invalid dashboard configuration response/,
      );
    }
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("query answers keep MX and TXT record boundaries", async () => {
  const originalFetch = globalThis.fetch;
  try {
    for (const [type, answers] of [
      [
        "MX",
        [
          "example.test.\t300\tIN\tMX\t10 mx1.example.test.",
          "example.test.\t300\tIN\tMX\t20 mx2.example.test.",
        ],
      ],
      [
        "TXT",
        [
          'example.test.\t300\tIN\tTXT\t"first, A (inside text)"',
          'example.test.\t300\tIN\tTXT\t"second"',
        ],
      ],
    ] as const) {
      globalThis.fetch = async () =>
        Response.json({
          responseType: "RESOLVED",
          returnCode: "NOERROR",
          reason: "RESOLVED",
          response: answers.join(", "),
          answers,
        });
      const result = await executeQuery("example.test", type);
      assert.deepEqual(result.answers, [...answers]);
    }
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("summary cards do not depend on top-list endpoints", async () => {
  const originalFetch = globalThis.fetch;
  const requests: string[] = [];
  globalThis.fetch = async (input) => {
    const url = String(input);
    requests.push(url);
    if (url === "/api/stats/summary") {
      return Response.json({ totalQueries: 42, cacheHitRate: 0.5 });
    }
    if (url === "/api/stats/lists") {
      return Response.json({ listedDomains: 12 });
    }
    return Response.json({}, { status: 503 });
  };
  try {
    const snapshot = await fetchStatsSnapshot();
    assert.equal(snapshot.summary.totalQueries, 42);
    assert.equal(snapshot.summary.cacheHitRate, 50);
    assert.equal(snapshot.summary.listedDomains, 12);
    assert.deepEqual(requests.sort(), [
      "/api/stats/lists",
      "/api/stats/summary",
    ]);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("query logs abort the request when the last observer leaves", async () => {
  const originalFetch = globalThis.fetch;
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  let requestSignal: AbortSignal | null | undefined;
  globalThis.fetch = (_input, options) => {
    requestSignal = options?.signal;
    return new Promise((_resolve, reject) => {
      requestSignal?.addEventListener("abort", () => {
        reject(new DOMException("Aborted", "AbortError"));
      });
    });
  };
  const observer = new QueryObserver(client, {
    queryKey: ["query-logs", { limit: 10 }],
    queryFn: ({ signal }) => fetchQueryLogs({ limit: 10 }, signal),
  });
  const unsubscribe = observer.subscribe(() => {});
  try {
    assert.ok(requestSignal);
    assert.equal(requestSignal.aborted, false);
    unsubscribe();
    assert.equal(requestSignal.aborted, true);
    assert.equal(observer.getCurrentResult().error, null);
  } finally {
    unsubscribe();
    client.clear();
    globalThis.fetch = originalFetch;
  }
});
