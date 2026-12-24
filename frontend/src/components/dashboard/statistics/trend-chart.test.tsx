import assert from "node:assert/strict";
import { test } from "node:test";
import { Window } from "happy-dom";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

test("failed trend requests show an error and retry recovers", async () => {
  const browser = new Window({ url: "https://localhost/" });
  browser.HTMLElement.prototype.getBoundingClientRect = () =>
    new browser.DOMRect(0, 0, 640, 250);
  Object.defineProperties(browser.HTMLElement.prototype, {
    clientWidth: {
      configurable: true,
      get(this: HTMLElement) {
        return this.getBoundingClientRect().width;
      },
    },
    clientHeight: {
      configurable: true,
      get(this: HTMLElement) {
        return this.getBoundingClientRect().height;
      },
    },
  });
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    HTMLElement: browser.HTMLElement,
    Element: browser.Element,
    Node: browser.Node,
    MutationObserver: browser.MutationObserver,
    ResizeObserver: browser.ResizeObserver,
    getComputedStyle: browser.getComputedStyle.bind(browser),
    requestAnimationFrame: browser.requestAnimationFrame.bind(browser),
    cancelAnimationFrame: browser.cancelAnimationFrame.bind(browser),
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const saved = new Map<string, PropertyDescriptor | undefined>();
  for (const [name, value] of Object.entries(globals)) {
    saved.set(name, Object.getOwnPropertyDescriptor(globalThis, name));
    Object.defineProperty(globalThis, name, { configurable: true, value });
  }
  const originalFetch = globalThis.fetch;
  const { createRoot } = await import("react-dom/client");
  const { TrendChart } =
    await import("~/components/dashboard/statistics/trend-chart");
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
    assert.fail("Timed out waiting for trend data");
  };
  try {
    await act(async () =>
      root.render(
        <QueryClientProvider client={client}>
          <TrendChart range="24h" onRangeChange={() => {}} />
        </QueryClientProvider>,
      ),
    );
    const key = ["queries-over-time", "24h", "none", ""];
    await waitFor(() => client.getQueryState(key)?.status === "error");
    assert.match(
      container.querySelector('[role="alert"]')?.textContent ?? "",
      /Unable to load query history/,
    );
    const retry = Array.from(container.querySelectorAll("button")).find(
      (item) => item.textContent === "Retry",
    );
    assert.ok(retry);
    healthy = true;
    await act(async () => retry.click());
    await waitFor(() => client.getQueryState(key)?.status === "success");
    assert.equal(container.querySelector('[role="alert"]'), null);
    let trendSignal: AbortSignal | null | undefined;
    globalThis.fetch = (input, options) => {
      if (String(input).includes("hourly_trend")) {
        trendSignal = options?.signal;
        return new Promise((_resolve, reject) => {
          options?.signal?.addEventListener("abort", () =>
            reject(options.signal?.reason),
          );
        });
      }
      return Promise.resolve(Response.json([]));
    };
    await act(async () => {
      void client.invalidateQueries({ queryKey: key });
    });
    assert.ok(trendSignal);
    await act(async () => {
      await client.cancelQueries({ queryKey: key });
    });
    assert.equal(trendSignal.aborted, true);
    assert.equal(
      container.querySelector("[data-chart] style") !== null,
      false,
      "chart colors must work without injecting a runtime stylesheet",
    );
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

for (const { scale, expectedRatio } of [
  { scale: "sqrt", expectedRatio: 0.1 },
  { scale: "linear", expectedRatio: 0.01 },
  { scale: "symlog", expectedRatio: 0.34708 },
  { scale: null, expectedRatio: 0.1 },
] as const) {
  test(`query trends use ${scale ?? "default sqrt"} without scale controls`, async () => {
    const browser = new Window({ url: "https://localhost/" });
    browser.HTMLElement.prototype.getBoundingClientRect = function () {
      return new browser.DOMRect(
        0,
        0,
        640,
        this.classList.contains("recharts-legend-wrapper") ? 24 : 250,
      );
    };
    Object.defineProperties(browser.HTMLElement.prototype, {
      clientWidth: {
        configurable: true,
        get(this: HTMLElement) {
          return this.getBoundingClientRect().width;
        },
      },
      clientHeight: {
        configurable: true,
        get(this: HTMLElement) {
          return this.getBoundingClientRect().height;
        },
      },
    });
    const globals = {
      window: browser,
      document: browser.document,
      navigator: browser.navigator,
      HTMLElement: browser.HTMLElement,
      Element: browser.Element,
      Node: browser.Node,
      MutationObserver: browser.MutationObserver,
      ResizeObserver: browser.ResizeObserver,
      getComputedStyle: browser.getComputedStyle.bind(browser),
      requestAnimationFrame: browser.requestAnimationFrame.bind(browser),
      cancelAnimationFrame: browser.cancelAnimationFrame.bind(browser),
      IS_REACT_ACT_ENVIRONMENT: true,
    };
    const saved = new Map<string, PropertyDescriptor | undefined>();
    for (const [name, value] of Object.entries(globals)) {
      saved.set(name, Object.getOwnPropertyDescriptor(globalThis, name));
      Object.defineProperty(globalThis, name, { configurable: true, value });
    }
    const originalFetch = globalThis.fetch;
    const { createRoot } = await import("react-dom/client");
    const { TrendChart } =
      await import("~/components/dashboard/statistics/trend-chart");
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const container = browser.document.createElement("div");
    browser.document.body.append(container);
    const root = createRoot(
      container as unknown as Parameters<typeof createRoot>[0],
    );
    const data = [
      {
        time: "2026-01-01T00:00:00Z",
        total: 0,
        blocked: 0,
        cached: 0,
      },
      {
        time: "2026-01-01T01:00:00Z",
        total: 10,
        blocked: 1,
        cached: 0,
      },
      {
        time: "2026-01-01T02:00:00Z",
        total: 1000,
        blocked: 100,
        cached: 50,
      },
    ];
    globalThis.fetch = async (input) =>
      String(input) === "/api/dashboard/config"
        ? scale === null
          ? Response.json({}, { status: 503 })
          : Response.json({ scaleAlgo: scale })
        : Response.json(data);
    const waitFor = async (check: () => boolean) => {
      for (let i = 0; i < 300; i++) {
        await act(async () => {
          await new Promise((resolve) => setTimeout(resolve, 10));
        });
        if (check()) return;
      }
      assert.fail("Timed out waiting for trend data");
    };
    try {
      await act(async () =>
        root.render(
          <QueryClientProvider client={client}>
            <TrendChart range="24h" onRangeChange={() => {}} />
          </QueryClientProvider>,
        ),
      );
      const heights = () =>
        (
          container.querySelector(".recharts-area-curve")?.getAttribute("d") ??
          ""
        )
          .split(/[MLC]/)
          .slice(1)
          .map((segment) => Number(segment.split(",").at(-1)));
      await waitFor(() => {
        const [zero, , peak] = heights();
        return zero !== undefined && peak !== undefined && zero > peak;
      });
      const [zero, night, peak] = heights();
      assert.ok(
        zero !== undefined && night !== undefined && peak !== undefined,
      );
      const ratio = (zero - night) / (zero - peak);
      assert.ok(
        Math.abs(ratio - expectedRatio) < 0.001,
        `Nighttime height ratio ${ratio} should be ${expectedRatio}`,
      );
      assert.match(
        container.querySelector(".recharts-yAxis-tick-labels")?.textContent ??
          "",
        /1K/,
      );
      const buttons = Array.from(container.querySelectorAll("button"));
      assert.ok(buttons.some((item) => item.textContent === "Total"));
      assert.ok(
        buttons.every(
          (item) => !["Linear", "Log", "Sqrt"].includes(item.textContent ?? ""),
        ),
      );

      const key = ["queries-over-time", "24h", "none", ""];
      await act(async () =>
        client.setQueryData(
          key,
          data.map((point) => ({ ...point, total: 0, blocked: 0, cached: 0 })),
        ),
      );
      await waitFor(() => {
        const values = heights();
        return (
          values.length === 3 &&
          values.every(
            (value) =>
              Number.isFinite(value) &&
              Math.abs(value - (values[0] ?? NaN)) < 0.001,
          )
        );
      });
      await act(async () => client.setQueryData(key, []));
      await waitFor(
        () => container.querySelector(".recharts-area-curve") === null,
      );
      for (const path of container.querySelectorAll("path")) {
        assert.doesNotMatch(path.getAttribute("d") ?? "", /NaN|Infinity/);
      }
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
}
