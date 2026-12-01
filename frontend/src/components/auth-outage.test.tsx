import assert from "node:assert/strict";
import { test } from "node:test";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Window } from "happy-dom";
import { AuthGuard } from "~/components/auth-guard";

for (const failure of ["server", "transport"]) {
  test(`initial ${failure} outage keeps navigation and allows retry`, async () => {
    const browser = new Window({ url: "https://localhost/" });
    const redirects: string[] = [];
    const globals = {
      window: {
        document: browser.document,
        location: {
          pathname: "/",
          replace: (path: string) => redirects.push(path),
        },
      },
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
    globalThis.fetch = async () => {
      if (++requests === 1) {
        if (failure === "transport") throw new TypeError("Connection failed");
        return new Response(null, { status: 503 });
      }
      return Response.json({ enabled: true, authenticated: true });
    };
    const { createRoot } = await import("react-dom/client");
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    });
    const container = globalThis.document.createElement("div");
    const root = createRoot(container);
    const settle = async () => {
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 20));
      });
    };
    try {
      await act(async () => {
        root.render(
          <QueryClientProvider client={client}>
            <AuthGuard>
              <p>Protected dashboard</p>
            </AuthGuard>
          </QueryClientProvider>,
        );
      });
      await settle();
      assert.deepEqual(redirects, []);
      assert.doesNotMatch(container.textContent ?? "", /Protected dashboard/);
      assert.ok(container.querySelector('[role="alert"]'));
      const retry = container.querySelector("button");
      assert.ok(retry);
      await act(async () => retry.click());
      await settle();
      assert.equal(requests, 2);
      assert.equal(container.textContent, "Protected dashboard");
      assert.deepEqual(redirects, []);
    } finally {
      await act(async () => root.unmount());
      client.clear();
      globalThis.fetch = originalFetch;
      await browser.happyDOM.close();
      for (const [key, descriptor] of saved) {
        if (descriptor) Object.defineProperty(globalThis, key, descriptor);
        else Reflect.deleteProperty(globalThis, key);
      }
    }
  });
}
