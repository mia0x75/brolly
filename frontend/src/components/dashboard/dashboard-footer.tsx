"use client";

import { useQuery } from "@tanstack/react-query";
import { fetchServerVersion } from "~/lib/api";

const REPOSITORY_URL = "https://github.com/mia0x75/denyzer";

function releaseURL(version: string): string | null {
  return /^v\d+\.\d+\.\d+(?:-[0-9A-Za-z]+(?:\.[0-9A-Za-z]+)*)?$/.test(version)
    ? `${REPOSITORY_URL}/releases/tag/${version}`
    : null;
}

export function DashboardFooter() {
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
    <footer className="text-muted-foreground from-muted/20 via-muted/10 mt-8 flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-t-lg border-t bg-gradient-to-b to-transparent px-2 pt-4 text-sm">
      <span>
        Powered by Denyzer ·{" "}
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
      <a
        href={REPOSITORY_URL}
        target="_blank"
        rel="noreferrer"
        className="text-foreground underline-offset-4 hover:underline"
      >
        GitHub ↗
      </a>
    </footer>
  );
}
