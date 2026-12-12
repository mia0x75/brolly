"use client";

import { useQuery } from "@tanstack/react-query";
import { fetchServerVersion } from "~/lib/api";

const REPOSITORY_URL = "https://github.com/mia0x75/brolly";

function releaseURL(version: string): string | null {
  return /^v\d+\.\d+\.\d+(?:-[0-9A-Za-z]+(?:\.[0-9A-Za-z]+)*)?$/.test(version)
    ? `${REPOSITORY_URL}/releases/tag/${version}`
    : null;
}

export function Footer() {
  const { data, isError } = useQuery({
    queryKey: ["server-version"],
    queryFn: fetchServerVersion,
    staleTime: Infinity,
  });
  const version = data?.version;
  const versionLabel = isError
    ? "version unavailable"
    : (version ?? "loading…");
  const versionHref = version ? releaseURL(version) : null;

  return (
    <footer className="mt-8 border-t bg-[color-mix(in_srgb,var(--card)_40%,var(--background))]">
      <div className="text-muted-foreground container mx-auto flex max-w-5xl flex-wrap items-center justify-between gap-x-4 gap-y-2 px-6 py-4 text-sm">
        <span>
          Powered by Brolly ·{" "}
          {versionHref ? (
            <a
              href={versionHref}
              target="_blank"
              rel="noreferrer"
              className="text-foreground underline-offset-4 hover:underline"
            >
              {versionLabel}
            </a>
          ) : (
            versionLabel
          )}
        </span>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          <a
            href="https://mia0x75.github.io/brolly/"
            target="_blank"
            rel="noreferrer"
            className="text-foreground underline-offset-4 hover:underline"
          >
            Documentation ↗
          </a>
          <a
            href={REPOSITORY_URL}
            target="_blank"
            rel="noreferrer"
            className="text-foreground underline-offset-4 hover:underline"
          >
            GitHub ↗
          </a>
        </div>
      </div>
    </footer>
  );
}
