import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";
import { runInNewContext } from "node:vm";

test("API documentation adds CSRF headers only to same-origin writes", async () => {
  const html = await readFile(
    new URL("../../../web/static/rapidoc.html", import.meta.url),
    "utf8",
  );
  for (const page of [
    "https://localhost/static/rapidoc.html",
    "file:///static/rapidoc.html",
  ]) {
    const document = new EventTarget();
    const location = new URL(page);
    for (const match of html.matchAll(
      /<script\b([^>]*)>([\s\S]*?)<\/script>/g,
    )) {
      const [, attributes, script] = match;
      assert.notEqual(attributes, undefined);
      assert.notEqual(script, undefined);
      if (attributes && /\bsrc=/.test(attributes)) continue;
      assert.ok(script);
      runInNewContext(script, { document, location, URL });
    }
    for (const method of [
      "GET",
      "HEAD",
      "OPTIONS",
      "POST",
      "PUT",
      "PATCH",
      "DELETE",
      "post",
      "get",
    ]) {
      for (const url of [
        "/api/cache/flush",
        "https://localhost/api/cache/flush",
        "https://localhost:443/api/cache/flush",
        "https://other.example/api/cache/flush",
        "https://localhost.example/api/cache/flush",
        "http://localhost/api/cache/flush",
        "https://localhost:444/api/cache/flush",
        "data:text/plain,ignored",
      ]) {
        const request = {
          url,
          method,
          headers: new Headers({ "Content-Type": "application/json" }),
        };
        document.dispatchEvent(
          new CustomEvent("before-try", { detail: { request } }),
        );
        const shouldAddHeader =
          location.origin !== "null" &&
          new URL(url, location).origin === location.origin &&
          !["GET", "HEAD", "OPTIONS"].includes(method.toUpperCase());
        const outgoing = new Request(new URL(url, location), request);
        assert.equal(
          outgoing.headers.get("X-Brolly-CSRF"),
          shouldAddHeader ? "1" : null,
          `${page}: ${method} ${url}`,
        );
        assert.equal(outgoing.headers.get("Content-Type"), "application/json");
      }
    }
  }
});
