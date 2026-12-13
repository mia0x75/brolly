import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryObserver } from "@tanstack/react-query";
import {
  cleanupHistory,
  executeQuery,
  fetchDashboardConfig,
  fetchQueryLogs,
  fetchSearchClients,
  fetchSearchDomains,
  fetchStatsSnapshot,
  fetchTopClients,
  fetchTopDomains,
} from "~/lib/api";

test("cleanup failures report rows that were already deleted", async () => {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async (input, options) => {
    assert.equal(String(input), "/api/stats/cleanup?months=1");
    assert.equal(options?.method, "POST");
    return Response.json(
      {
        months: 1,
        queryLogsDeleted: 1,
        metricsDeleted: 0,
        error:
          "Cleanup stopped. Deleted query logs: 1; metric rows: 0. maintenance unavailable",
      },
      { status: 500 },
    );
  };
  try {
    await assert.rejects(
      cleanupHistory(1),
      /Deleted query logs: 1; metric rows: 0/,
    );
  } finally {
    globalThis.fetch = originalFetch;
  }
});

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

for (const sample of [
  {
    name: "domain",
    reason: "BLOCKED (ads: ads.example.test)",
    responseType: "BLOCKED",
    detail: "ads",
  },
  {
    name: "CNAME",
    reason: "BLOCKED CNAME (ads: tracker.example.test)",
    responseType: "BLOCKED",
    detail: "ads",
  },
  {
    name: "IPv4",
    reason: "BLOCKED IP (ads: 192.0.2.1)",
    responseType: "BLOCKED",
    detail: "ads",
  },
  {
    name: "IPv6",
    reason: "BLOCKED IP (ads: 2001:db8::1)",
    responseType: "BLOCKED",
    detail: "ads",
  },
  {
    name: "HTTPS target",
    reason: "BLOCKED HTTPS (ads: tracker.example.test)",
    responseType: "BLOCKED",
    detail: "ads",
  },
  {
    name: "SVCB target",
    reason: "BLOCKED SVCB (ads: tracker.example.test)",
    responseType: "BLOCKED",
    detail: "ads",
  },
  {
    name: "empty reason",
    reason: "",
    responseType: "BLOCKED",
    detail: null,
  },
  {
    name: "no group",
    reason: "BLOCKED (ALLOWLIST ONLY)",
    responseType: "BLOCKED",
    detail: null,
  },
  {
    name: "resolved",
    reason: "RESOLVED",
    responseType: "RESOLVED",
    detail: null,
  },
]) {
  test(`query tool preserves blocking group detail for ${sample.name}`, async () => {
    const originalFetch = globalThis.fetch;
    globalThis.fetch = async () =>
      Response.json({
        reason: sample.reason,
        response: "",
        responseType: sample.responseType,
        returnCode: "NOERROR",
        answers: [],
      });
    try {
      const result = await executeQuery("example.test", "A");
      assert.equal(result.detail, sample.detail);
      assert.equal(result.responseType, sample.responseType);
      assert.deepEqual(result.answers, []);
    } finally {
      globalThis.fetch = originalFetch;
    }
  });
}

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
    assert.equal(snapshot.lists?.listedDomains, 12);
    assert.deepEqual(requests.sort(), [
      "/api/stats/lists",
      "/api/stats/summary",
    ]);
  } finally {
    globalThis.fetch = originalFetch;
  }
});

test("unavailable list statistics keep the summary without inventing zeros", async () => {
  const originalFetch = globalThis.fetch;
  try {
    for (const networkFailure of [false, true]) {
      globalThis.fetch = async (input) => {
        if (String(input) === "/api/stats/summary") {
          return Response.json({ totalQueries: 42, cacheHitRate: 0.5 });
        }
        if (networkFailure) throw new Error("MOCK_NETWORK_FAILURE");
        return Response.json({ error: "unavailable" }, { status: 503 });
      };
      const snapshot = await fetchStatsSnapshot();
      assert.equal(snapshot.summary.totalQueries, 42);
      assert.equal(snapshot.summary.cacheHitRate, 50);
      assert.equal(snapshot.lists, null);
    }
  } finally {
    globalThis.fetch = originalFetch;
  }
});

for (const [name, queryFn] of [
  [
    "query logs",
    (signal: AbortSignal) => fetchQueryLogs({ limit: 10 }, signal),
  ],
  [
    "top domains",
    (signal: AbortSignal) =>
      fetchTopDomains({ range: "24h", filter: "all" }, signal),
  ],
  [
    "top clients",
    (signal: AbortSignal) =>
      fetchTopClients({ range: "24h", filter: "all" }, signal),
  ],
  [
    "search domains",
    (signal: AbortSignal) =>
      fetchSearchDomains({ range: "24h", query: "example", limit: 10 }, signal),
  ],
  [
    "search clients",
    (signal: AbortSignal) =>
      fetchSearchClients({ range: "24h", query: "device", limit: 10 }, signal),
  ],
] as const) {
  test(`${name} abort the request when the last observer leaves`, async () => {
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
      queryKey: [name],
      queryFn: async ({ signal }) => queryFn(signal),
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
}
