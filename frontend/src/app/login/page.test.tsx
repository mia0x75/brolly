import assert from "node:assert/strict";
import { test } from "node:test";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { Window } from "happy-dom";
import { act } from "react";
import LoginPage from "~/app/login/page";
import { fetchAuthStatus } from "~/lib/auth";

for (const status of ["loading", "failed", "enabled"] as const) {
  test(`sign-in remains available when authentication status is ${status}`, () => {
    const client = new QueryClient({
      defaultOptions: { queries: { retryOnMount: false } },
    });
    if (status === "enabled") {
      client.setQueryData(["authentication"], {
        enabled: true,
        authenticated: false,
      });
    }
    if (status === "failed") {
      const query = client.getQueryCache().build(client, {
        queryKey: ["authentication"],
        queryFn: fetchAuthStatus,
        retry: false,
      });
      query.setState({ status: "error", error: new Error("Unavailable") });
    }

    try {
      const html = renderToStaticMarkup(
        <QueryClientProvider client={client}>
          <LoginPage />
        </QueryClientProvider>,
      );
      const submit = html.match(/<button\b[^>]*type="submit"[^>]*>/)?.[0];
      assert.ok(submit, "the sign-in form must have a submit button");
      assert.doesNotMatch(submit, /\bdisabled(?:=|\s|>)/);
      assert.match(html, /<form\b[^>]*method="post"/);
      if (status === "failed") {
        assert.match(html, /role="alert"/);
        assert.match(
          html,
          /Unable to check authentication\. You can still try signing in\./,
        );
      }
    } finally {
      client.clear();
    }
  });
}

for (const scenario of [
  {
    name: "a valid browser cookie",
    body: { enabled: true, authenticated: true },
    redirect: true,
  },
  {
    name: "no browser session",
    body: { enabled: true, authenticated: false },
    redirect: false,
  },
  {
    name: "a stale stored token without a page session",
    body: { enabled: true, authenticated: false },
    initialToken: "MOCK_STALE_TOKEN",
    redirect: false,
  },
  {
    name: "disabled authentication",
    body: { enabled: false, authenticated: false },
    redirect: true,
  },
]) {
  test(`the login page handles ${scenario.name} without a redirect loop`, async () => {
    const browser = new Window({ url: "https://localhost/login/" });
    if (scenario.initialToken) {
      browser.sessionStorage.setItem("brolly_token", scenario.initialToken);
    }
    const redirects: string[] = [];
    const globals = {
      window: {
        document: browser.document,
        sessionStorage: browser.sessionStorage,
        location: {
          pathname: "/login/",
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
    globalThis.fetch = async (input) => {
      assert.equal(String(input), "/api/login");
      return Response.json(scenario.body);
    };
    const { createRoot } = await import("react-dom/client");
    const container = document.createElement("div");
    const root = createRoot(container);
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    });
    try {
      await act(async () => {
        root.render(
          <QueryClientProvider client={client}>
            <LoginPage />
          </QueryClientProvider>,
        );
      });
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 20));
      });
      assert.deepEqual(redirects, scenario.redirect ? ["/"] : []);
      assert.equal(
        browser.sessionStorage.getItem("brolly_token"),
        scenario.initialToken ?? null,
      );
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
