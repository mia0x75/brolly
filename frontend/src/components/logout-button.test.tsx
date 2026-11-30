import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Window } from "happy-dom";
import { act } from "react";

test("logout remains usable when a newer shared session keeps the page open", async () => {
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
  const saved = new Map<string, PropertyDescriptor | undefined>();
  for (const [name, value] of Object.entries(globals)) {
    saved.set(name, Object.getOwnPropertyDescriptor(globalThis, name));
    Object.defineProperty(globalThis, name, { configurable: true, value });
  }
  const originalFetch = globalThis.fetch;
  const { createRoot } = await import("react-dom/client");
  const { LogoutButton } = await import("~/components/logout-button");
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  client.setQueryData(["authentication"], {
    enabled: true,
    authenticated: true,
  });
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);
  const oldLogout = Promise.withResolvers<Response>();
  const requests: string[] = [];
  globalThis.fetch = async (input) => {
    requests.push(String(input));
    return String(input) === "/api/logout"
      ? oldLogout.promise
      : Response.json({ enabled: true, authenticated: true });
  };
  try {
    await act(async () => {
      root.render(
        <QueryClientProvider client={client}>
          <LogoutButton />
        </QueryClientProvider>,
      );
    });
    const button = container.querySelector("button");
    assert.ok(button);
    await act(async () => button.click());
    assert.equal(button.disabled, true);
    assert.equal(button.textContent, "Signing out…");
    await act(async () => {
      oldLogout.resolve(new Response(null, { status: 204 }));
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    assert.deepEqual(requests, ["/api/logout", "/api/login"]);
    assert.deepEqual(redirects, []);
    assert.equal(button.disabled, false);
    assert.equal(button.textContent, "Sign out");
  } finally {
    await act(async () => root.unmount());
    client.clear();
    globalThis.fetch = originalFetch;
    for (const [name, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, name, descriptor);
      else Reflect.deleteProperty(globalThis, name);
    }
    await browser.happyDOM.abort();
  }
});
