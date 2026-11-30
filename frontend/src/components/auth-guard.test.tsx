import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { Window } from "happy-dom";
import { act } from "react";
import { AuthGuard } from "~/components/auth-guard";
import { apiFetch, login, UnauthorizedError } from "~/lib/auth";

const loadingDashboard =
  '<main class="container mx-auto max-w-5xl px-4 py-6 sm:py-8"><p class="sr-only" role="status">Loading dashboard…</p></main>';

for (const scenario of [
  { name: "loading", enabled: undefined, token: null, visible: false },
  {
    name: "refreshing",
    enabled: undefined,
    token: "test-token",
    visible: false,
  },
  { name: "unauthenticated", enabled: true, token: null, visible: false },
  { name: "signed in", enabled: true, token: "test-token", visible: true },
  { name: "loopback without auth", enabled: false, token: null, visible: true },
]) {
  test(`dashboard guard: ${scenario.name}`, () => {
    const originalWindow = Object.getOwnPropertyDescriptor(
      globalThis,
      "window",
    );
    Object.defineProperty(globalThis, "window", {
      configurable: true,
      value: { sessionStorage: { getItem: () => scenario.token } },
    });
    const client = new QueryClient();
    if (scenario.enabled !== undefined) {
      client.setQueryData(["authentication"], { enabled: scenario.enabled });
    }
    try {
      const html = renderToStaticMarkup(
        <QueryClientProvider client={client}>
          <AuthGuard>
            <p>Protected dashboard</p>
          </AuthGuard>
        </QueryClientProvider>,
      );
      assert.equal(
        html,
        scenario.visible ? "<p>Protected dashboard</p>" : loadingDashboard,
      );
    } finally {
      client.clear();
      if (originalWindow) {
        Object.defineProperty(globalThis, "window", originalWindow);
      } else {
        Reflect.deleteProperty(globalThis, "window");
      }
    }
  });
}

test("old API and initial status 401s do not sign out a newer login", async () => {
  const window = new Window({ url: "https://localhost/" });
  const redirects: string[] = [];
  const globals = {
    window: {
      document: window.document,
      sessionStorage: window.sessionStorage,
      location: {
        pathname: "/",
        replace: (path: string) => redirects.push(path),
      },
    },
    document: window.document,
    navigator: window.navigator,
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
  const { createRoot } = await import("react-dom/client");
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  });
  const container = globalThis.document.createElement("div");
  const root = createRoot(container);
  const oldStatus = Promise.withResolvers<Response>();
  const oldAPI = Promise.withResolvers<Response>();
  let statusRequests = 0;
  window.sessionStorage.setItem("brolly_token", "old-token");
  globalThis.fetch = async (input, options) => {
    if (options?.method === "POST") {
      return Response.json({ token: "new-token" });
    }
    if (String(input) === "/api/stats") return oldAPI.promise;
    assert.equal(String(input), "/api/login");
    return ++statusRequests === 1
      ? oldStatus.promise
      : Response.json({ enabled: true, token: "new-token" });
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
    assert.equal(statusRequests, 1);
    const rejected = assert.rejects(apiFetch("/api/stats"), UnauthorizedError);
    await login("admin", "test-only-password");
    await act(async () => {
      oldAPI.resolve(new Response(null, { status: 401 }));
      oldStatus.resolve(new Response(null, { status: 401 }));
      await rejected;
      await new Promise((resolve) => setTimeout(resolve, 20));
    });
    assert.equal(container.textContent, "Protected dashboard");
    assert.equal(window.sessionStorage.getItem("brolly_token"), "new-token");
    assert.deepEqual(redirects, []);
    assert.deepEqual(client.getQueryData(["authentication"]), {
      enabled: true,
      authenticated: true,
    });
  } finally {
    await act(async () => root.unmount());
    client.clear();
    globalThis.fetch = originalFetch;
    await window.happyDOM.close();
    for (const [key, descriptor] of originals) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else Reflect.deleteProperty(globalThis, key);
    }
  }
});

for (const scenario of [
  { name: "without an answer", data: undefined, visible: false },
  {
    name: "after a background failure",
    data: { enabled: true },
    visible: true,
  },
]) {
  test(`failed authentication status: ${scenario.name}`, () => {
    const originalWindow = Object.getOwnPropertyDescriptor(
      globalThis,
      "window",
    );
    Object.defineProperty(globalThis, "window", {
      configurable: true,
      value: { sessionStorage: { getItem: () => "test-token" } },
    });
    const client = new QueryClient({
      defaultOptions: { queries: { retryOnMount: false } },
    });
    const query = client.getQueryCache().build(client, {
      queryKey: ["authentication"],
      queryFn: async () => ({ enabled: true }),
      retry: false,
    });
    query.setState({
      status: "error",
      data: scenario.data,
      error: new Error("Unavailable"),
    });
    try {
      const html = renderToStaticMarkup(
        <QueryClientProvider client={client}>
          <AuthGuard>
            <p>Protected dashboard</p>
          </AuthGuard>
        </QueryClientProvider>,
      );
      assert.equal(
        html,
        scenario.visible ? "<p>Protected dashboard</p>" : loadingDashboard,
      );
    } finally {
      client.clear();
      if (originalWindow) {
        Object.defineProperty(globalThis, "window", originalWindow);
      } else {
        Reflect.deleteProperty(globalThis, "window");
      }
    }
  });
}
