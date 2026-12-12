import assert from "node:assert/strict";
import { test } from "node:test";
import { Window } from "happy-dom";
import { act } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

test("footer keeps documentation and version links across version states", async () => {
  const browser = new Window({ url: "https://localhost/" });
  const globals = {
    window: browser,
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
  const { Footer } = await import("./footer");
  const container = browser.document.createElement("div");
  browser.document.body.append(container);
  const root = createRoot(
    container as unknown as Parameters<typeof createRoot>[0],
  );
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const cases = [
    {
      name: "release",
      payload: { version: "v1.2.3" },
      text: "v1.2.3",
      release: true,
    },
    {
      name: "prerelease",
      payload: { version: "v1.2.3-rc.1" },
      text: "v1.2.3-rc.1",
      release: true,
    },
    {
      name: "development",
      payload: { version: "abc1234" },
      text: "abc1234",
      release: false,
    },
    {
      name: "unversioned",
      payload: { version: "dev" },
      text: "dev",
      release: false,
    },
    {
      name: "invalid response",
      payload: {},
      text: "version unavailable",
      release: false,
    },
    {
      name: "request failure",
      payload: {},
      status: 503,
      text: "version unavailable",
      release: false,
    },
  ];
  try {
    for (const entry of cases) {
      client.clear();
      let requested = false;
      globalThis.fetch = async (input, init) => {
        requested = true;
        assert.equal(String(input), "/api/version");
        assert.equal(new Headers(init?.headers).has("Authorization"), false);
        assert.equal(init?.credentials, "same-origin");
        return Response.json(entry.payload, { status: entry.status ?? 200 });
      };
      await act(async () =>
        root.render(
          <QueryClientProvider client={client}>
            <Footer key={entry.name} />
          </QueryClientProvider>,
        ),
      );
      for (
        let i = 0;
        i < 100 && !container.textContent?.includes(entry.text);
        i++
      ) {
        await act(async () => {
          await new Promise((resolve) => setTimeout(resolve, 10));
        });
      }
      assert.equal(requested, true, entry.name);
      const footer = container.querySelector("footer");
      assert.ok(footer);
      assert.match(footer.textContent ?? "", /Powered by Brolly/);
      assert.ok(footer.textContent?.includes(entry.text), entry.name);
      const links = Array.from(footer.querySelectorAll("a"));
      assert.ok(
        links.some(
          (link) =>
            link.href === "https://github.com/mia0x75/brolly" &&
            link.textContent?.includes("GitHub"),
        ),
      );
      const documentation = links.find((link) =>
        link.textContent?.includes("Documentation"),
      );
      assert.ok(documentation, "the footer must link to Documentation");
      assert.equal(documentation.href, "https://mia0x75.github.io/brolly/");
      assert.equal(documentation.target, "_blank");
      assert.ok(documentation.relList.contains("noreferrer"));
      const release = links.find((link) =>
        link.href.includes("/releases/tag/"),
      );
      assert.equal(Boolean(release), entry.release, entry.name);
      if (release) {
        assert.equal(
          release.href,
          `https://github.com/mia0x75/brolly/releases/tag/${entry.text}`,
        );
      }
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
