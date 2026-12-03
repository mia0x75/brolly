import assert from "node:assert/strict";
import { test } from "node:test";
import {
  environmentManager,
  focusManager,
  QueryClient,
  QueryClientProvider,
} from "@tanstack/react-query";
import { Window } from "happy-dom";
import { act } from "react";

test("blocking status follows external changes and preserves countdown and group scope", async () => {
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
  const originalIsServer = environmentManager.isServer();
  environmentManager.setIsServer(() => false);
  const originalFetch = globalThis.fetch;
  const originalNow = Date.now;
  const originalInterval = globalThis.setInterval;
  const originalClearInterval = globalThis.clearInterval;
  const ticks = new Map<
    number,
    { callback: () => void; delay: number; nextAt: number }
  >();
  let nextTimer = 0;
  let now = originalNow();
  Date.now = () => now;
  Object.defineProperty(globalThis, "setInterval", {
    configurable: true,
    value: (callback: () => void, delay: number) => {
      const timer = ++nextTimer;
      ticks.set(timer, { callback, delay, nextAt: now + delay });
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
      for (const timer of [...ticks.values()]) {
        if (now < timer.nextAt) continue;
        timer.nextAt = now + timer.delay;
        timer.callback();
      }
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

    const nearZero = Promise.withResolvers<Response>();
    globalThis.fetch = () => nearZero.promise;
    await act(async () => {
      client.setQueryData(["blocking-status"], {
        enabled: false,
        autoEnableInSec: 1,
      });
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    await tick();
    assert.match(container.textContent ?? "", /Re-enabling/);
    await act(async () => {
      nearZero.resolve(Response.json({ enabled: false, autoEnableInSec: 1 }));
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.match(container.textContent ?? "", /Re-enabling/);
    assert.doesNotMatch(container.textContent ?? "", /Auto-enables in/);

    globalThis.fetch = async () =>
      Response.json({ enabled: false, autoEnableInSec: 300 });
    await tick();
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.match(container.textContent ?? "", /Auto-enables in 5m 00s/);
    for (const remaining of ["4m 59s", "4m 58s", "4m 57s"]) {
      await tick();
      assert.ok(
        container.textContent?.includes(`Auto-enables in ${remaining}`),
      );
      assert.doesNotMatch(container.textContent ?? "", /Re-enabling/);
    }
    await act(async () => {
      client.setQueryData(["blocking-status"], {
        enabled: false,
        autoEnableInSec: 297,
      });
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.match(container.textContent ?? "", /Auto-enables in 4m 57s/);

    const renewed = Promise.withResolvers<Response>();
    globalThis.fetch = () => renewed.promise;
    now += 296_000;
    await tick();
    assert.match(container.textContent ?? "", /Re-enabling/);
    await act(async () => {
      renewed.resolve(Response.json({ enabled: false, autoEnableInSec: 297 }));
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.match(container.textContent ?? "", /Auto-enables in 4m 57s/);
    globalThis.fetch = async () =>
      Response.json({ enabled: true, autoEnableInSec: 0 });
    await act(async () => {
      await client.invalidateQueries({ queryKey: ["blocking-status"] });
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.match(container.textContent ?? "", /Blocking is currently enabled/);
    await act(async () => {
      client.setQueryData(["blocking-status"], {
        enabled: false,
        autoEnableInSec: 0,
      });
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.match(
      container.textContent ?? "",
      /disabled until manually enabled/,
    );

    let enabled = false;
    let enableRequests = 0;
    let statusRequests = 0;
    let autoEnableInSec = 0;
    let disabledGroups = ["ads", "tracking"];
    globalThis.fetch = async (input, init) => {
      if (String(input) === "/api/blocking/enable") {
        assert.equal(init?.method, "POST");
        enabled = true;
        enableRequests++;
        return new Response(null, { status: 204 });
      }
      assert.equal(String(input), "/api/blocking/status");
      statusRequests++;
      return Response.json({
        enabled,
        autoEnableInSec,
        disabledGroups: enabled ? [] : disabledGroups,
      });
    };
    const refresh = async () => {
      await act(async () => {
        await client.invalidateQueries({ queryKey: ["blocking-status"] });
        await new Promise((resolve) => setTimeout(resolve, 20));
      });
    };
    await refresh();
    assert.match(container.textContent ?? "", /Groups disabled/);
    assert.match(
      container.textContent ?? "",
      /Blocking for groups ads, tracking/,
    );
    assert.doesNotMatch(container.textContent ?? "", /Blocking is disabled/);
    assert.match(
      container.textContent ?? "",
      /disabled until manually enabled/,
    );

    autoEnableInSec = 300;
    await refresh();
    assert.match(
      container.textContent ?? "",
      /Blocking for groups ads, tracking/,
    );
    assert.match(container.textContent ?? "", /Auto-enables in 5m 00s/);
    autoEnableInSec = 1;
    now += 300_000;
    await tick();
    assert.match(
      container.textContent ?? "",
      /Blocking for groups ads, tracking/,
    );
    assert.match(container.textContent ?? "", /Re-enabling/);

    const enableButton = container.querySelector("button");
    assert.ok(enableButton);
    assert.equal(enableButton.textContent?.trim(), "Enable all groups");
    await act(async () => {
      enableButton.click();
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.equal(enableRequests, 1);
    assert.match(container.textContent ?? "", /Blocking is currently enabled/);
    assert.doesNotMatch(container.textContent ?? "", /Blocking for groups/);
    assert.doesNotMatch(container.textContent ?? "", /Enable all groups/);

    const beforePause = statusRequests;
    focusManager.setFocused(false);
    enabled = false;
    autoEnableInSec = 0;
    disabledGroups = [];
    for (let i = 0; i < 5; i++) await tick();
    focusManager.setFocused(true);
    for (let i = 0; i < 24; i++) await tick();
    assert.equal(statusRequests, beforePause);
    await tick();
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.equal(statusRequests, beforePause + 1);
    assert.match(container.textContent ?? "", /Disabled/);
    assert.match(
      container.textContent ?? "",
      /disabled until manually enabled/,
    );
    assert.equal(
      container.querySelector("button")?.textContent?.trim(),
      "Enable",
    );

    enabled = true;
    for (let i = 0; i < 30; i++) await tick();
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.equal(statusRequests, beforePause + 2);
    assert.match(container.textContent ?? "", /Blocking is currently enabled/);
    assert.equal(enableRequests, 1);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    focusManager.setFocused(undefined);
    environmentManager.setIsServer(() => originalIsServer);
    globalThis.fetch = originalFetch;
    Date.now = originalNow;
    globalThis.setInterval = originalInterval;
    globalThis.clearInterval = originalClearInterval;
    await window.happyDOM.close();
    for (const [key, descriptor] of originals) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else Reflect.deleteProperty(globalThis, key);
    }
    assert.equal(ticks.size, 0);
  }
});
