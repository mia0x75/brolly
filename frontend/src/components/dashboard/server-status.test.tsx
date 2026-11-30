import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Window } from "happy-dom";
import { act } from "react";

test("auto-enable polling publishes a slow status without restarting it", async () => {
  const window = new Window({ url: "https://localhost/" });
  const globals = {
    window,
    document: window.document,
    navigator: window.navigator,
    HTMLElement: window.HTMLElement,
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
  const originalNow = Date.now;
  const originalInterval = globalThis.setInterval;
  const originalClearInterval = globalThis.clearInterval;
  const ticks = new Map<number, () => void>();
  let nextTimer = 0;
  let now = originalNow();
  Date.now = () => now;
  Object.defineProperty(globalThis, "setInterval", {
    configurable: true,
    value: (callback: () => void) => {
      const timer = ++nextTimer;
      ticks.set(timer, callback);
      return timer;
    },
  });
  Object.defineProperty(globalThis, "clearInterval", {
    configurable: true,
    value: (timer: number) => ticks.delete(timer),
  });
  const { createRoot } = await import("react-dom/client");
  const { ServerStatus } = await import("~/components/dashboard/server-status");
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  client.setQueryData(["blocking-status"], {
    enabled: false,
    autoEnableInSec: 1,
  });
  const container = globalThis.document.createElement("div");
  globalThis.document.body.append(container);
  const root = createRoot(container);
  const slow = Promise.withResolvers<Response>();
  let requests = 0;
  globalThis.fetch = (input) => {
    assert.equal(String(input), "/api/blocking/status");
    requests++;
    return slow.promise;
  };
  const tick = async () => {
    now += 1000;
    await act(async () => {
      for (const callback of [...ticks.values()]) callback();
    });
  };
  try {
    await act(async () => {
      root.render(
        <QueryClientProvider client={client}>
          <ServerStatus />
        </QueryClientProvider>,
      );
    });
    await tick();
    assert.match(container.textContent ?? "", /Re-enabling/);
    for (let i = 0; i < 3; i++) await tick();
    assert.equal(requests, 1);
    await act(async () => {
      slow.resolve(Response.json({ enabled: true, autoEnableInSec: 0 }));
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.deepEqual(client.getQueryData(["blocking-status"]), {
      enabled: true,
      autoEnableInSec: 0,
    });
    assert.match(container.textContent ?? "", /Blocking is currently enabled/);
    await tick();
    assert.equal(requests, 1);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    globalThis.fetch = originalFetch;
    Date.now = originalNow;
    globalThis.setInterval = originalInterval;
    globalThis.clearInterval = originalClearInterval;
    await window.happyDOM.close();
    for (const [key, descriptor] of originals) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else Reflect.deleteProperty(globalThis, key);
    }
  }
});
