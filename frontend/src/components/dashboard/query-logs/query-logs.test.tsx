import assert from "node:assert/strict";
import { test } from "node:test";
import { Window } from "happy-dom";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

test("DNS log filters, errors and paging", { timeout: 30_000 }, async () => {
  const browser = new Window({ url: "https://localhost/" });
  const values = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    getComputedStyle: browser.getComputedStyle.bind(browser),
    requestAnimationFrame: browser.requestAnimationFrame.bind(browser),
    cancelAnimationFrame: browser.cancelAnimationFrame.bind(browser),
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const saved = new Map<string, PropertyDescriptor | undefined>();
  const install = (name: string, value: unknown) => {
    saved.set(name, Object.getOwnPropertyDescriptor(globalThis, name));
    Object.defineProperty(globalThis, name, { configurable: true, value });
  };
  for (const name of [
    "HTMLElement",
    "HTMLFormElement",
    "HTMLInputElement",
    "HTMLButtonElement",
    "HTMLSelectElement",
    "HTMLTextAreaElement",
    "Element",
    "Node",
    "NodeFilter",
    "DocumentFragment",
    "MutationObserver",
    "ResizeObserver",
    "CustomEvent",
    "Event",
    "EventTarget",
  ])
    install(name, Reflect.get(browser, name));
  for (const [name, value] of Object.entries(values)) install(name, value);
  const originalFetch = globalThis.fetch;
  const { createRoot } = await import("react-dom/client");
  const { QueryLogs } = await import("./query-logs");
  const { QueryTool } = await import("~/components/dashboard/query-tool");
  const { toast } = await import("sonner");
  const cursors: Array<string | null> = [];
  const filters: URLSearchParams[] = [];
  const pending = Promise.withResolvers<Response>();
  let failLogs = true;
  let showPageItems = false;
  const domain = "a-long-domain-name.for-query-log-filtering.example.test";
  const items = [
    ["", "A"],
    [null, "HTTPS"],
    ["known-client", "PTR"],
    [null, "A"],
    ["   ", "A"],
  ].map(([clientName, questionType], index) => ({
    id: String(index + 1),
    requestTs: "2026-11-29T12:00:00Z",
    clientIp: index === 3 ? null : `192.0.2.${index + 1}`,
    clientName,
    durationMs: 1,
    reason: "test upstream",
    questionName: index === 3 ? null : index === 4 ? " " : domain,
    responseType: "RESOLVED",
    questionType,
  }));
  globalThis.fetch = async (input) => {
    const url = new URL(String(input), "https://localhost/");
    if (url.pathname !== "/api/logs/query") return Response.json([]);
    if (failLogs) return new Response("unavailable", { status: 503 });
    const cursor = url.searchParams.get("cursor");
    filters.push(url.searchParams);
    cursors.push(cursor);
    return cursor && !showPageItems
      ? pending.promise.then((response) => response.clone())
      : Response.json({ items, nextCursor: "page-two", hasMore: true });
  };
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  const container = browser.document.createElement("div");
  browser.document.body.appendChild(container);
  const root = createRoot(
    container as unknown as Parameters<typeof createRoot>[0],
  );
  const next = () => {
    const button = container.querySelector('button[aria-label="Next page"]');
    assert.ok(button instanceof browser.HTMLButtonElement);
    return button;
  };
  const refresh = async () => {
    const button = container.querySelector('button[aria-label="Refresh"]');
    assert.ok(button instanceof browser.HTMLButtonElement);
    await act(async () => button.click());
  };
  const logsFailed = () =>
    client
      .getQueryCache()
      .findAll({ queryKey: ["query-logs"] })
      .some((query) => query.state.status === "error");
  const waitFor = async (
    check: () => boolean,
    message = "Timed out waiting for pagination",
  ) => {
    for (let i = 0; i < 100; i++) {
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 10));
      });
      if (check()) return;
    }
    assert.fail(message);
  };
  try {
    await act(async () => {
      root.render(
        <QueryClientProvider client={client}>
          <QueryLogs />
        </QueryClientProvider>,
      );
    });
    await waitFor(logsFailed, "The initial request should fail");
    assert.match(
      container.querySelector('[role="alert"]')?.textContent ?? "",
      /Failed to fetch query logs/,
    );
    assert.doesNotMatch(container.textContent ?? "", /No results found/);
    failLogs = false;
    await refresh();
    await waitFor(() => !next().disabled);
    assert.equal(container.querySelector('[role="alert"]'), null);
    assert.match(container.textContent ?? "", /192\.0\.2\.1/);
    assert.match(container.textContent ?? "", /192\.0\.2\.2/);
    assert.match(container.textContent ?? "", /known-client/);
    assert.match(container.textContent ?? "", /HTTPS/);
    assert.match(container.textContent ?? "", /PTR/);
    failLogs = true;
    await refresh();
    await waitFor(logsFailed, "The background request should fail");
    assert.match(
      container.querySelector('[role="alert"]')?.textContent ?? "",
      /Failed to fetch query logs/,
    );
    assert.match(container.textContent ?? "", /known-client/);
    failLogs = false;
    await refresh();
    await waitFor(() => !logsFailed() && !next().disabled);
    assert.equal(container.querySelector('[role="alert"]'), null);
    failLogs = true;
    await act(async () => next().click());
    await waitFor(logsFailed, "The next page request should fail");
    assert.match(
      container.querySelector('[role="alert"]')?.textContent ?? "",
      /Failed to fetch query logs/,
    );
    assert.doesNotMatch(container.textContent ?? "", /No results found/);
    const returnToFirst = Array.from(container.querySelectorAll("button")).find(
      (button) => button.textContent === "Return to first page",
    );
    assert.ok(returnToFirst instanceof browser.HTMLButtonElement);
    await act(async () => returnToFirst.click());
    await waitFor(
      () => container.textContent?.includes("known-client") ?? false,
    );
    assert.equal(container.querySelector('[role="alert"]'), null);
    assert.match(container.textContent ?? "", /Page 1/);
    failLogs = false;
    await act(async () => {
      next().click();
    });
    await waitFor(() => cursors.includes("page-two"));
    assert.equal(next().disabled, true);
    await act(async () => {
      next().click();
      next().click();
    });
    assert.ok(container.textContent?.includes("Page 2"));
    assert.deepEqual(cursors, [null, null, "page-two"]);
    pending.resolve(
      Response.json({ items: [], nextCursor: "page-three", hasMore: true }),
    );
    await waitFor(() => !next().disabled);
    assert.match(container.textContent ?? "", /No results found/);
    await act(async () => {
      next().click();
    });
    await waitFor(() => cursors.includes("page-three"));
    assert.ok(container.textContent?.includes("Page 3"));
    assert.deepEqual(cursors, [null, null, "page-two", "page-three"]);
    const input = container.querySelector('input[role="combobox"]');
    assert.ok(input instanceof browser.HTMLInputElement);
    for (const type of ["domain", "client"]) {
      await act(async () => {
        input.focus();
        const setter = Object.getOwnPropertyDescriptor(
          browser.HTMLInputElement.prototype,
          "value",
        )?.set;
        assert.ok(setter);
        setter.call(input, "old-only.test");
        input.dispatchEvent(new browser.Event("input", { bubbles: true }));
      });
      await waitFor(
        () => browser.document.querySelectorAll('[role="option"]').length > 0,
      );
      const option = Array.from(
        browser.document.querySelectorAll('[role="option"]'),
      ).find((item) => item.textContent === `Filter ${type}: old-only.test`);
      assert.ok(
        option instanceof browser.HTMLElement,
        `Missing free-form ${type} filter`,
      );
      await act(async () => option.click());
      await waitFor(() =>
        filters.some(
          (params) =>
            params.get(type === "domain" ? "search" : "client") ===
            "old-only.test",
        ),
      );
      const clear = container.querySelector(
        'button[aria-label="Clear filter"]',
      );
      assert.ok(clear instanceof browser.HTMLButtonElement);
      await act(async () => clear.click());
    }
    for (const type of ["BOGUS", "REBIND", "SYNTHESIZED"]) {
      const trigger = container.querySelector(
        'button[aria-label="Response reason"]',
      );
      assert.ok(trigger instanceof browser.HTMLButtonElement);
      await act(async () => trigger.click());
      const option = Array.from(
        browser.document.querySelectorAll('[role="option"]'),
      ).find((item) => item.textContent === type);
      assert.ok(
        option instanceof browser.HTMLElement,
        `Missing response reason ${type}`,
      );
      await act(async () => option.click());
      await waitFor(() =>
        filters.some((params) => params.get("responseType") === type),
      );
    }
    const recordType = container.querySelector(
      '[aria-label="DNS record type"]',
    );
    assert.ok(
      recordType instanceof browser.HTMLInputElement,
      "The log filter must accept DNS types outside the query tool presets",
    );
    const setter = Object.getOwnPropertyDescriptor(
      browser.HTMLInputElement.prototype,
      "value",
    )?.set;
    assert.ok(setter);
    for (const [entered, expected] of [
      [" https ", "HTTPS"],
      ["PTR", "PTR"],
      ["TYPE65280", "TYPE65280"],
      ["", null],
    ] as const) {
      await waitFor(() => !next().disabled);
      await act(async () => {
        await client.invalidateQueries({
          queryKey: ["query-logs"],
          refetchType: "none",
        });
      });
      const previousRequests = filters.length;
      await act(async () => {
        setter.call(recordType, entered);
        recordType.dispatchEvent(new browser.Event("input", { bubbles: true }));
      });
      await act(async () => next().click());
      await waitFor(
        () =>
          filters.length > previousRequests &&
          filters.at(-1)?.get("questionType") === expected,
        `Timed out waiting for DNS record type ${JSON.stringify(entered)}`,
      );
      assert.equal(
        filters
          .slice(previousRequests)
          .find((params) => params.get("questionType") === expected)
          ?.get("cursor"),
        null,
        "A new DNS type must start at the first page even when Next is clicked before debounce",
      );
      assert.ok(container.textContent?.includes("Page 1"));
    }

    showPageItems = true;
    await act(async () => {
      await client.invalidateQueries({ queryKey: ["query-logs"] });
      setter.call(recordType, "HTTPS");
      recordType.dispatchEvent(new browser.Event("input", { bubbles: true }));
    });
    const pageSize = container.querySelector(
      'button[aria-label="Rows per page"]',
    );
    assert.ok(pageSize instanceof browser.HTMLButtonElement);
    await act(async () => pageSize.click());
    const twentyRows = Array.from(
      browser.document.querySelectorAll('[role="option"]'),
    ).find((option) => option.textContent === "20");
    assert.ok(twentyRows instanceof browser.HTMLElement);
    await act(async () => twentyRows.click());
    const autoRefresh = container.querySelector('[role="switch"]');
    assert.ok(autoRefresh instanceof browser.HTMLButtonElement);
    await act(async () => autoRefresh.click());
    await waitFor(
      () =>
        !next().disabled &&
        filters.at(-1)?.get("questionType") === "HTTPS" &&
        filters.at(-1)?.get("limit") === "20",
    );

    for (const [type, value] of [
      ["client", "known-client"],
      ["domain", domain],
      ["domain", domain],
      ["client", "192.0.2.1"],
      ["client", "192.0.2.5"],
      ["client", "192.0.2.2"],
      ["client", "192.0.2.2"],
    ] as const) {
      await act(async () => next().click());
      await waitFor(() => !next().disabled);
      assert.match(container.textContent ?? "", /Page 2/);
      const link = container.querySelector(
        `tbody button[aria-label="Filter by ${type}: ${value}"]`,
      );
      assert.ok(link instanceof browser.HTMLButtonElement);
      assert.equal(link.type, "button");
      assert.equal(link.textContent, value);
      assert.equal(link.tabIndex, 0);
      await act(async () => link.focus());
      assert.equal(browser.document.activeElement, link);
      const previousRequests = filters.length;
      await act(async () => link.click());
      await waitFor(() => filters.length > previousRequests);
      await waitFor(() => !next().disabled);
      assert.equal(
        input.value,
        `${type === "client" ? "Client" : "Domain"}: ${value}`,
      );
      assert.match(container.textContent ?? "", /Page 1/);
      const params = filters.at(-1);
      assert.ok(params);
      assert.equal(params.get(type === "client" ? "client" : "search"), value);
      assert.equal(params.get(type === "client" ? "search" : "client"), null);
      assert.equal(params.get("cursor"), null);
      assert.equal(params.get("responseType"), "SYNTHESIZED");
      assert.equal(params.get("questionType"), "HTTPS");
      assert.equal(params.get("limit"), "20");
      assert.equal(autoRefresh.getAttribute("aria-checked"), "false");
    }
    assert.equal(
      container.querySelectorAll("tbody tr:nth-child(4) button").length,
      0,
    );
    assert.equal(
      container.querySelectorAll("tbody tr:nth-child(5) button").length,
      1,
    );
    const sameClient = container.querySelector(
      'button[aria-label="Filter by client: 192.0.2.2"]',
    );
    assert.ok(sameClient instanceof browser.HTMLButtonElement);
    await act(async () => sameClient.click());
    assert.equal(input.value, "Client: 192.0.2.2");
    const clearCellFilter = container.querySelector(
      'button[aria-label="Clear filter"]',
    );
    assert.ok(clearCellFilter instanceof browser.HTMLButtonElement);
    await act(async () => clearCellFilter.click());
    assert.equal(input.value, "");

    await act(async () => {
      root.render(
        <QueryClientProvider client={client}>
          <QueryTool />
        </QueryClientProvider>,
      );
    });
    const queryType = container.querySelector(
      'button[aria-label="DNS record type"]',
    );
    assert.ok(queryType instanceof browser.HTMLButtonElement);
    await act(async () => queryType.click());
    assert.deepEqual(
      Array.from(browser.document.querySelectorAll('[role="option"]')).map(
        (option) => option.textContent,
      ),
      ["A", "AAAA", "CNAME", "MX", "TXT"],
    );
  } finally {
    pending.resolve(Response.json({ items: [], hasMore: false }));
    await act(async () => {
      toast.dismiss();
      root.unmount();
    });
    client.clear();
    globalThis.fetch = originalFetch;
    await browser.happyDOM.close();
    for (const [name, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor);
      else Reflect.deleteProperty(globalThis, name);
    }
  }
});
