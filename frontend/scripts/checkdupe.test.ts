import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";

test("duplicate TSX components fail the duplication gate", () => {
  const dir = mkdtempSync(join(tmpdir(), "brolly-checkdupe-"));
  try {
    const config: unknown = JSON.parse(
      readFileSync(new URL("../.jscpd.json", import.meta.url), "utf8"),
    );
    assert.ok(config && typeof config === "object");
    const fixture = `export function Example({ name }: { name: string }) {
  return (
    <section className="rounded border p-4">
      <header className="flex items-center justify-between">
        <h2 className="text-lg font-bold">{name}</h2>
        <button type="button">Refresh details</button>
      </header>
      <main className="space-y-4">
        <p>Review the current state before saving changes.</p>
        <ul className="list-disc">
          <li>Inspect the current configuration.</li>
          <li>Check the recent request history.</li>
        </ul>
      </main>
      <footer><button type="button">Save configuration</button></footer>
    </section>
  );
}
`;
    writeFileSync(join(dir, "first.tsx"), fixture);
    writeFileSync(join(dir, "second.tsx"), fixture);
    const configPath = join(dir, "config.json");
    writeFileSync(
      configPath,
      JSON.stringify({
        ...config,
        pattern: "**/*.tsx",
        gitignore: false,
        reporters: ["json"],
        output: dir,
      }),
    );
    const result = spawnSync(
      process.execPath,
      [join(process.cwd(), "node_modules/.bin/jscpd"), "--config", configPath],
      { encoding: "utf8", cwd: dir },
    );
    assert.ifError(result.error);
    assert.equal(result.status, 1, result.stdout + result.stderr);
    const report: unknown = JSON.parse(
      readFileSync(join(dir, "jscpd-report.json"), "utf8"),
    );
    assert.ok(report && typeof report === "object" && "duplicates" in report);
    assert.ok(Array.isArray(report.duplicates) && report.duplicates.length > 0);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
