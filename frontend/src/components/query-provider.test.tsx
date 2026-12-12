import assert from "node:assert/strict";
import { test } from "node:test";
import { act } from "react";
import {
  onlineManager,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import { Window } from "happy-dom";
import { fetchAuthStatus } from "~/lib/auth";
import { TestBroadcastChannel } from "~/lib/broadcast-channel.test-utils";

test("local reads start and report failures while the browser is offline", async () => {
  const browser = new Window({ url: "https://localhost/" });
  Object.defineProperty(browser, "BroadcastChannel", {
    value: TestBroadcastChannel,
  });
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const saved = new Map(
    Object.keys(globals).map((key) => [
      key,
      Object.getOwnPropertyDescriptor(globalThis, key),
    ]),
  );
  for (const [key, value] of Object.entries(globals)) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  const originalFetch = globalThis.fetch;
  let requests = 0;
  let unavailable = false;
  globalThis.fetch = async () => {
    requests++;
    return unavailable
      ? new Response(null, { status: 503 })
      : Response.json({ enabled: false, authenticated: false });
  };
  const { createRoot } = await import("react-dom/client");
  const { QueryProvider } = await import("~/components/query-provider");
  let client: QueryClient | undefined;
  function LocalStatus({ attempt }: { attempt: number }) {
    client = useQueryClient();
    const { data, error } = useQuery({
      queryKey: ["local-status", attempt],
      queryFn: fetchAuthStatus,
      retry: false,
    });
    return <p>{error ? "unavailable" : data ? "reachable" : "waiting"}</p>;
  }
  const container = globalThis.document.createElement("div");
  const root = createRoot(container);
  const render = async (attempt: number) => {
    await act(async () =>
      root.render(
        <QueryProvider>
          <LocalStatus attempt={attempt} />
        </QueryProvider>,
      ),
    );
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
  };
  onlineManager.setOnline(true);
  try {
    await render(1);
    assert.equal(container.textContent, "reachable");
    await act(async () => browser.dispatchEvent(new browser.Event("offline")));
    assert.equal(onlineManager.isOnline(), false);
    await render(2);
    assert.equal(requests, 2);
    assert.equal(container.textContent, "reachable");
    unavailable = true;
    await render(3);
    assert.equal(container.textContent, "unavailable");
    assert.equal(requests, 3);
  } finally {
    await act(async () => root.unmount());
    client?.clear();
    onlineManager.setOnline(true);
    globalThis.fetch = originalFetch;
    await browser.happyDOM.close();
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else Reflect.deleteProperty(globalThis, key);
    }
  }
});

test("session broadcasts refresh settled authentication queries", async () => {
  const browser = new Window({ url: "https://localhost/" });
  Object.defineProperty(browser, "BroadcastChannel", {
    value: TestBroadcastChannel,
  });
  const globals = {
    window: browser,
    document: browser.document,
    navigator: browser.navigator,
    IS_REACT_ACT_ENVIRONMENT: true,
  };
  const saved = new Map(
    Object.keys(globals).map((key) => [
      key,
      Object.getOwnPropertyDescriptor(globalThis, key),
    ]),
  );
  for (const [key, value] of Object.entries(globals)) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  const originalFetch = globalThis.fetch;
  let authenticated = false;
  let requests = 0;
  globalThis.fetch = async () => {
    requests++;
    return Response.json({ enabled: true, authenticated });
  };
  const { createRoot } = await import("react-dom/client");
  const { QueryProvider } = await import("~/components/query-provider");
  let client: QueryClient | undefined;
  function AuthenticationStatus() {
    client = useQueryClient();
    const { data } = useQuery({
      queryKey: ["authentication"],
      queryFn: fetchAuthStatus,
    });
    return <p>{data?.authenticated ? "signed in" : "signed out"}</p>;
  }
  const container = globalThis.document.createElement("div");
  const root = createRoot(container);
  const peer = new TestBroadcastChannel("brolly-session");
  const settle = async () =>
    act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
  try {
    await act(async () =>
      root.render(
        <QueryProvider>
          <AuthenticationStatus />
        </QueryProvider>,
      ),
    );
    await settle();
    assert.equal(container.textContent, "signed out");
    assert.equal(requests, 1);

    await act(async () => peer.postMessage("ignored"));
    await settle();
    assert.equal(requests, 1);

    authenticated = true;
    await act(async () => peer.postMessage("changed"));
    await settle();
    assert.equal(container.textContent, "signed in");
    assert.equal(requests, 2);

    authenticated = false;
    await act(async () => peer.postMessage("changed"));
    await settle();
    assert.equal(container.textContent, "signed out");
    assert.equal(requests, 3);

    assert.ok(client);
    const settledClient = client;
    await act(async () => root.render(null));
    await settledClient.fetchQuery({
      queryKey: ["authentication"],
      queryFn: fetchAuthStatus,
    });
    assert.equal(requests, 3);
    peer.postMessage("changed");
    await settledClient.fetchQuery({
      queryKey: ["authentication"],
      queryFn: fetchAuthStatus,
    });
    assert.equal(requests, 3, "unmount removes the session subscription");
  } finally {
    await act(async () => root.unmount());
    client?.clear();
    peer.close();
    globalThis.fetch = originalFetch;
    await browser.happyDOM.close();
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else Reflect.deleteProperty(globalThis, key);
    }
  }
});
