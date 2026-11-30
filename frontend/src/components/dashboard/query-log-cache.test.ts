import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { invalidateQueryLogs } from "~/components/dashboard/query-log-cache";
import { fetchQueryLogs } from "~/lib/api";

test("purging cancels the first log fetch before requesting fresh history", async () => {
  const originalFetch = globalThis.fetch;
  const oldResponse = Promise.withResolvers<Response>();
  const firstStarted = Promise.withResolvers<void>();
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const signals: (AbortSignal | null | undefined)[] = [];
  globalThis.fetch = async (_input, options) => {
    signals.push(options?.signal);
    if (signals.length === 1) {
      firstStarted.resolve();
      return oldResponse.promise;
    }
    return Response.json({ items: [], hasMore: false });
  };
  const observer = new QueryObserver(client, {
    queryKey: ["query-logs", { limit: 10 }],
    queryFn: ({ signal }) => fetchQueryLogs({ limit: 10 }, signal),
  });
  const unsubscribe = observer.subscribe(() => {});
  try {
    await firstStarted.promise;
    const invalidated = invalidateQueryLogs(client);
    oldResponse.resolve(
      Response.json({
        items: [
          {
            id: "1",
            requestTs: "2026-01-01T00:00:00Z",
            clientIp: "192.0.2.1",
            clientName: "MOCK_CLIENT",
            durationMs: 10,
            reason: "RESOLVED",
            questionName: "deleted.example",
            responseType: "RESOLVED",
            questionType: "A",
          },
        ],
        hasMore: false,
      }),
    );
    await invalidated;
    assert.equal(signals[0]?.aborted, true);
    assert.equal(signals.length, 2);
    assert.deepEqual(observer.getCurrentResult().data?.items, []);
  } finally {
    oldResponse.resolve(Response.json({ items: [], hasMore: false }));
    unsubscribe();
    client.clear();
    globalThis.fetch = originalFetch;
  }
});
