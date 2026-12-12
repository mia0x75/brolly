import assert from "node:assert/strict";
import { afterEach, beforeEach, test } from "node:test";
import { type QueryClient, useQueryClient } from "@tanstack/react-query";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { QueryProvider } from "~/components/query-provider";
import { TestBroadcastChannel } from "~/lib/broadcast-channel.test-utils";
import {
  apiFetch,
  fetchAuthStatus,
  login,
  logout,
  shouldSignOut,
  UnauthorizedError,
} from "~/lib/auth";

const originalFetch = globalThis.fetch;
const originalWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
let redirects: string[] = [];
let requests: { url: string; options?: RequestInit }[] = [];
let response = new Response();
let pathname = "/";
let fetchError: Error | undefined;

beforeEach(() => {
  redirects = [];
  requests = [];
  pathname = "/";
  fetchError = undefined;
  response = Response.json({ enabled: true, authenticated: false });
  Object.defineProperty(globalThis, "window", {
    configurable: true,
    value: {
      BroadcastChannel: TestBroadcastChannel,
      get sessionStorage() {
        throw new Error("Authentication must work without Web Storage");
      },
      get localStorage() {
        throw new Error("Authentication must work without Web Storage");
      },
      location: {
        get pathname() {
          return pathname;
        },
        replace: (path: string) => redirects.push(path),
      },
    },
  });
  globalThis.fetch = async (input, options) => {
    requests.push({ url: String(input), options });
    if (fetchError) throw fetchError;
    return response;
  };
});

afterEach(() => {
  globalThis.fetch = originalFetch;
  if (originalWindow) {
    Object.defineProperty(globalThis, "window", originalWindow);
  } else {
    Reflect.deleteProperty(globalThis, "window");
  }
});

test("the guard uses server authentication state", () => {
  assert.equal(shouldSignOut(undefined), false);
  assert.equal(shouldSignOut({ enabled: true, authenticated: false }), true);
  assert.equal(shouldSignOut({ enabled: true, authenticated: true }), false);
  assert.equal(shouldSignOut({ enabled: false, authenticated: false }), false);
});

test("browser writes use cookies and a CSRF header while preserving the body", async () => {
  await apiFetch("/api/query", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: "{}",
  });
  const request = requests[0];
  assert.ok(request);
  const headers = new Headers(request.options?.headers);
  assert.equal(headers.has("Authorization"), false);
  assert.equal(headers.get("X-Brolly-CSRF"), "1");
  assert.equal(headers.get("Content-Type"), "application/json");
  assert.equal(request.options?.body, "{}");
  assert.equal(request.options?.credentials, "same-origin");
  assert.equal(request.options?.cache, "no-store");
});

for (const method of ["GET", "HEAD", "OPTIONS", "DELETE", "PUT", "patch"]) {
  test(`browser ${method} requests use the expected CSRF protection`, async () => {
    await apiFetch("/api/status", { method });
    const headers = new Headers(requests[0]?.options?.headers);
    assert.equal(headers.has("Authorization"), false);
    assert.equal(
      headers.has("X-Brolly-CSRF"),
      !["GET", "HEAD", "OPTIONS"].includes(method.toUpperCase()),
    );
  });
}

for (const path of ["/", "/docs/", "/login-other", "/login", "/login/"]) {
  test(`a confirmed 401 redirects without looping at ${path}`, async () => {
    pathname = path;
    response = new Response(null, { status: 401 });
    await assert.rejects(apiFetch("/api/stats"), UnauthorizedError);
    assert.deepEqual(
      redirects,
      path === "/login" || path === "/login/" ? [] : ["/login/"],
    );
  });
}

test("401 during server rendering does not access window", async () => {
  Reflect.deleteProperty(globalThis, "window");
  response = new Response(null, { status: 401 });
  await assert.rejects(apiFetch("/api/stats"), UnauthorizedError);
});

test("an old API 401 preserves a newer login in this tab", async () => {
  const oldResponse = Promise.withResolvers<Response>();
  globalThis.fetch = async (_input, options) =>
    options?.method === "POST"
      ? new Response(null, { status: 204 })
      : oldResponse.promise;
  const pending = assert.rejects(apiFetch("/api/stats"), UnauthorizedError);
  await login("MOCK_ADMIN", "MOCK_PASSWORD");
  oldResponse.resolve(new Response(null, { status: 401 }));
  await pending;
  assert.deepEqual(redirects, []);
});

test("an API 401 rechecks a newer shared cookie without retrying the operation", async () => {
  globalThis.fetch = async (input, options) => {
    requests.push({ url: String(input), options });
    return String(input) === "/api/login"
      ? Response.json({ enabled: true, authenticated: true })
      : new Response(null, { status: 401 });
  };
  await assert.rejects(
    apiFetch("/api/query", { method: "POST" }),
    UnauthorizedError,
  );
  assert.deepEqual(
    requests.map(({ url }) => url),
    ["/api/query", "/api/login"],
  );
  assert.deepEqual(redirects, []);
});

for (const status of ["network", "unavailable"] as const) {
  test(`an inconclusive ${status} status after 401 does not sign out`, async () => {
    globalThis.fetch = async (input) => {
      if (String(input) !== "/api/login")
        return new Response(null, { status: 401 });
      if (status === "network") throw new TypeError("Failed to fetch");
      return new Response(null, { status: 503 });
    };
    await assert.rejects(apiFetch("/api/stats"), UnauthorizedError);
    assert.deepEqual(redirects, []);
  });
}

for (const path of ["/", "/login", "/login/"]) {
  test(`transport failure at ${path} does not sign out or retry a write`, async () => {
    pathname = path;
    fetchError = new TypeError("Failed to fetch");
    await assert.rejects(
      apiFetch("/api/query", { method: "POST", body: "{}" }),
      /connection or HTTPS certificate/,
    );
    assert.deepEqual(redirects, []);
    assert.equal(requests.length, 1);
  });
}

test("query retry recovers using cookies", async () => {
  globalThis.fetch = async (input, options) => {
    requests.push({ url: String(input), options });
    if (requests.length === 1) throw new TypeError("Failed to fetch");
    return response;
  };
  let client: QueryClient | undefined;
  function CaptureClient() {
    client = useQueryClient();
    return null;
  }
  renderToStaticMarkup(
    createElement(QueryProvider, null, createElement(CaptureClient)),
  );
  assert.ok(client);
  try {
    await client.fetchQuery({
      queryKey: ["transport-retry"],
      queryFn: () => apiFetch("/api/stats"),
      retryDelay: 0,
    });
  } finally {
    client.clear();
  }
  assert.equal(requests.length, 2);
  for (const request of requests) {
    assert.equal(
      new Headers(request.options?.headers).has("Authorization"),
      false,
    );
    assert.equal(request.options?.credentials, "same-origin");
  }
  assert.deepEqual(redirects, []);
});

test("cancelled requests preserve the original error", async () => {
  for (const error of [
    new DOMException("Cancelled", "AbortError"),
    new TypeError("Custom abort reason"),
    new Error("Unexpected failure"),
  ]) {
    const controller = new AbortController();
    controller.abort(error);
    fetchError = error;
    await assert.rejects(
      apiFetch("/api/stats", { signal: controller.signal }),
      (caught) => caught === error,
    );
    assert.deepEqual(redirects, []);
  }
});

for (const status of [403, 429, 503]) {
  test(`HTTP ${status} does not sign out`, async () => {
    response = new Response("unavailable", { status });
    await assert.rejects(apiFetch("/api/stats"), new RegExp(`HTTP ${status}`));
    assert.deepEqual(redirects, []);
  });
}

for (const { name, contentType, body, message } of [
  {
    name: "plain text with a charset and trailing newline",
    contentType: "text/plain; charset=utf-8",
    body: "invalid query type\n",
    message: "HTTP 400: Bad Request: invalid query type",
  },
  {
    name: "a JSON error",
    contentType: "application/json",
    body: '{"error":"invalid query type"}',
    message: "HTTP 400: Bad Request: invalid query type",
  },
  {
    name: "empty plain text",
    contentType: "text/plain",
    body: "",
    message: "HTTP 400: Bad Request",
  },
  {
    name: "whitespace plain text",
    contentType: "text/plain",
    body: " \n",
    message: "HTTP 400: Bad Request",
  },
  {
    name: "malformed JSON",
    contentType: "application/json",
    body: '{"error":',
    message: "HTTP 400: Bad Request",
  },
  {
    name: "JSON without an error message",
    contentType: "application/json",
    body: '{"error":false}',
    message: "HTTP 400: Bad Request",
  },
  {
    name: "an HTML proxy response",
    contentType: "text/html",
    body: "<html><body>Proxy error</body></html>",
    message: "HTTP 400: Bad Request",
  },
  {
    name: "JSON marked as HTML",
    contentType: "text/html",
    body: '{"error":"Proxy error"}',
    message: "HTTP 400: Bad Request",
  },
]) {
  test(`API errors handle ${name}`, async () => {
    response = new Response(body, {
      status: 400,
      statusText: "Bad Request",
      headers: { "Content-Type": contentType },
    });
    await assert.rejects(apiFetch("/api/query"), { message });
    assert.deepEqual(redirects, []);
    assert.equal(requests.length, 1);
  });
}

test("browser login does not receive or store a token", async () => {
  response = new Response(null, { status: 204 });
  await login("MOCK_ADMIN", "MOCK_PASSWORD");
  const request = requests[0];
  assert.ok(request);
  assert.equal(request.url, "/api/login");
  assert.equal(request.options?.method, "POST");
  assert.equal(request.options?.credentials, "same-origin");
  assert.equal(new Headers(request.options?.headers).get("X-Brolly-CSRF"), "1");
  assert.equal(
    new Headers(request.options?.headers).get("X-Brolly-Session"),
    "cookie",
  );
  assert.deepEqual(JSON.parse(String(request.options?.body)), {
    username: "MOCK_ADMIN",
    password: "MOCK_PASSWORD",
  });
});

for (const [status, message] of [
  [200, "Invalid sign-in response"],
  [401, "Invalid username or password"],
  [429, "Too many sign-in attempts"],
  [503, "Sign-in is unavailable"],
] as const) {
  test(`browser login rejects HTTP ${status}`, async () => {
    response = new Response(null, { status });
    await assert.rejects(
      login("MOCK_ADMIN", "MOCK_PASSWORD"),
      new RegExp(message),
    );
    assert.deepEqual(redirects, []);
  });
}

test("authentication status uses booleans without storing returned data", async () => {
  response = Response.json({ enabled: true, authenticated: true });
  assert.deepEqual(await fetchAuthStatus(), {
    enabled: true,
    authenticated: true,
  });
  assert.equal(requests[0]?.options?.credentials, "same-origin");
});

for (const body of [
  null,
  {},
  { enabled: true },
  { enabled: true, authenticated: "yes" },
]) {
  test(`authentication status rejects ${JSON.stringify(body)}`, async () => {
    response = Response.json(body);
    await assert.rejects(fetchAuthStatus(), /Invalid authentication status/);
  });
}

for (const failure of ["response", "body", "network", "server"] as const) {
  test(`status ${failure} from before login cannot publish stale authentication`, async () => {
    const oldResponse = Promise.withResolvers<Response>();
    const oldBody = Promise.withResolvers<string>();
    let checks = 0;
    globalThis.fetch = async (_input, options) => {
      if (options?.method === "POST")
        return new Response(null, { status: 204 });
      if (++checks !== 1)
        return Response.json({ enabled: true, authenticated: true });
      if (failure === "body") {
        const first = Response.json({});
        first.json = async () => JSON.parse(await oldBody.promise) as unknown;
        return first;
      }
      return oldResponse.promise;
    };
    const pending = fetchAuthStatus();
    await Promise.resolve();
    await login("MOCK_ADMIN", "MOCK_PASSWORD");
    oldBody.resolve(JSON.stringify({ enabled: true, authenticated: false }));
    if (failure === "network")
      oldResponse.reject(new TypeError("Failed to fetch"));
    else
      oldResponse.resolve(
        new Response(null, { status: failure === "server" ? 503 : 401 }),
      );
    assert.deepEqual(await pending, { enabled: true, authenticated: true });
    assert.deepEqual(redirects, []);
  });
}

test("logout checks that the shared session is revoked before redirecting", async () => {
  const peer = new TestBroadcastChannel("brolly-session");
  const messages: unknown[] = [];
  peer.onmessage = ({ data }) => messages.push(data);
  globalThis.fetch = async (input, options) => {
    requests.push({ url: String(input), options });
    return String(input) === "/api/logout"
      ? new Response(null, { status: 204 })
      : response;
  };
  await logout();
  assert.deepEqual(
    requests.map(({ url }) => url),
    ["/api/logout", "/api/login"],
  );
  assert.deepEqual(messages, ["changed"]);
  assert.deepEqual(redirects, ["/login/"]);
  peer.close();
});

test("logout notifies peers after a queued login notification arrives during revocation", async () => {
  const peer = new TestBroadcastChannel("brolly-session");
  const revocation = Promise.withResolvers<Response>();
  const refreshes: Promise<void>[] = [];
  let authenticated = true;
  let peerAuthenticated = true;
  let writes = 0;
  peer.onmessage = ({ data }) => {
    if (data !== "changed") return;
    refreshes.push(
      fetchAuthStatus().then((status) => {
        peerAuthenticated = status.authenticated;
      }),
    );
  };
  globalThis.fetch = async (input) => {
    if (String(input) === "/api/logout") {
      writes++;
      return revocation.promise;
    }
    return Response.json({ enabled: true, authenticated });
  };
  try {
    const pending = logout();
    peer.postMessage("changed");
    authenticated = false;
    revocation.resolve(new Response(null, { status: 204 }));
    await pending;
    await Promise.all(refreshes);
    assert.equal(peerAuthenticated, false);
    assert.equal(writes, 1);
    assert.deepEqual(redirects, []);
  } finally {
    peer.close();
  }
});

for (const newerLogin of ["this tab", "another tab"] as const) {
  test(`a late logout preserves a newer login in ${newerLogin}`, async () => {
    const oldResponse = Promise.withResolvers<Response>();
    globalThis.fetch = async (input, options) => {
      if (String(input) === "/api/logout") return oldResponse.promise;
      if (options?.method === "POST")
        return new Response(null, { status: 204 });
      return Response.json({ enabled: true, authenticated: true });
    };
    const pending = logout();
    if (newerLogin === "this tab") await login("MOCK_ADMIN", "MOCK_PASSWORD");
    oldResponse.resolve(new Response(null, { status: 204 }));
    await pending;
    assert.deepEqual(redirects, []);
  });
}

for (const operation of ["API 401", "logout"] as const) {
  test(`a peer login while decoding ${operation} status invalidates the old answer`, async () => {
    const peer = new TestBroadcastChannel("brolly-session");
    const decoding = Promise.withResolvers<void>();
    const oldBody = Promise.withResolvers<unknown>();
    let checks = 0;
    globalThis.fetch = async (input, options) => {
      requests.push({ url: String(input), options });
      if (String(input) !== "/api/login")
        return new Response(null, {
          status: operation === "API 401" ? 401 : 204,
        });
      if (++checks > 1)
        return Response.json({ enabled: true, authenticated: true });
      const status = Response.json({});
      status.json = async () => {
        decoding.resolve();
        return oldBody.promise;
      };
      return status;
    };
    try {
      const pending =
        operation === "API 401"
          ? assert.rejects(
              apiFetch("/api/query", { method: "POST" }),
              UnauthorizedError,
            )
          : logout();
      await decoding.promise;
      peer.postMessage("changed");
      oldBody.resolve({ enabled: true, authenticated: false });
      await pending;
      assert.deepEqual(redirects, []);
      assert.equal(checks, 2);
      assert.equal(
        requests.filter(({ options }) => options?.method === "POST").length,
        1,
      );
    } finally {
      peer.close();
    }
  });
}

test("successful login broadcasts only a non-secret change notification", async () => {
  const peer = new TestBroadcastChannel("brolly-session");
  const messages: unknown[] = [];
  peer.onmessage = ({ data }) => messages.push(data);
  response = new Response(null, { status: 204 });
  try {
    await login("MOCK_ADMIN", "MOCK_PASSWORD");
    assert.deepEqual(messages, ["changed"]);
  } finally {
    peer.close();
  }
});

for (const failure of ["network", "server"] as const) {
  test(`failed logout ${failure} keeps the current page`, async () => {
    if (failure === "network") fetchError = new TypeError("Failed to fetch");
    else response = new Response(null, { status: 503 });
    await assert.rejects(logout());
    assert.deepEqual(redirects, []);
    assert.equal(requests.length, 1);
  });
}
