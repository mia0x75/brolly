"use client";

import { Activity, ChartPie, Database, List } from "lucide-react";
import { formatCount, formatPercent } from "~/lib/utils";
import { useQuery } from "@tanstack/react-query";
import { fetchStatsSnapshot } from "~/lib/api";
import { StatCard } from "./stat-card";
import { Button } from "~/components/ui/button";

export function StatisticsOverview() {
  const {
    data: snapshot,
    isLoading,
    isError,
    isFetching,
    refetch,
  } = useQuery({
    queryKey: ["stats-snapshot"],
    queryFn: ({ signal }) => fetchStatsSnapshot(signal),
  });
  const overview = snapshot?.summary;
  const listed = snapshot?.lists;

  if (!isLoading && !overview && !isError) {
    return null;
  }

  return (
    <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
      {isError && (
        <div className="col-span-full flex flex-wrap items-center gap-2">
          <p role="status" className="text-muted-foreground text-sm">
            Unable to load statistics.
            {overview && " Showing the last loaded figures."}
          </p>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={isFetching}
            onClick={() => void refetch()}
          >
            Retry
          </Button>
        </div>
      )}
      {(isLoading || overview) && (
        <>
          <StatCard
            title="Total Queries"
            value={overview?.totalQueries ?? 0}
            icon={Activity}
            isLoading={isLoading}
            tooltip="All queries ever recorded. The all-time counter survives a history cleanup and a restart."
            detail={
              overview
                ? `${overview.avgResponseMs} ms avg. response`
                : "0 ms avg. response"
            }
          />
          <StatCard
            title="Query Outcomes"
            value={overview?.blocked ?? 0}
            valueLabel="blocked"
            icon={ChartPie}
            badge={
              overview
                ? {
                    value: `${formatPercent(overview.blockedPercentage)}%`,
                    variant: "destructive",
                  }
                : undefined
            }
            isLoading={isLoading}
            tooltip="All blocked, dropped, and failed queries ever recorded. The all-time counters survive a history cleanup and a restart."
            detail={
              overview
                ? `${formatCount(overview.dropped)} dropped · ${formatCount(overview.errors)} errors`
                : "0 dropped · 0 errors"
            }
          />
          <StatCard
            title="Cache Hit Rate"
            value={overview ? `${formatPercent(overview.cacheHitRate)}%` : "0%"}
            icon={Database}
            isLoading={isLoading}
            tooltip="Share of cached and forwarded lookups served from the cache. The all-time counters survive a history cleanup and a restart."
            detail={
              overview
                ? `${formatCount(overview.cacheEntries)} cached entries`
                : "0 cached entries"
            }
          />
          <StatCard
            title="Listed Domains"
            value={listed?.listedDomains ?? "Unavailable"}
            icon={List}
            isLoading={isLoading}
            tooltip="Total domains in blocklists"
            detail={
              listed
                ? `${listed.denylistGroups} deny groups · ${formatCount(listed.allowlistDomains)} allowlisted`
                : "List statistics are unavailable."
            }
          />
        </>
      )}
    </div>
  );
}
