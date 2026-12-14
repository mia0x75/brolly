"use client";

import type { ColumnDef } from "@tanstack/react-table";
import type { LogEntry } from "~/lib/api-types";
import type { logTableFeatures } from "~/components/dashboard/query-logs/table-features";
import type { QueryLogFilter } from "./query-log-filter-combobox";

import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from "~/components/ui/tooltip";
import { Badge, type BadgeVariants } from "~/components/ui/badge";
import { OverflowTooltip } from "~/components/overflow-tooltip";

export function createQueryLogColumns(
  onFilter: (value: QueryLogFilter) => void,
): ColumnDef<typeof logTableFeatures, LogEntry>[] {
  function filterCell(type: "client" | "domain", value: string | null) {
    if (!value?.trim()) return null;

    return (
      <OverflowTooltip
        text={value}
        ariaLabel={`Filter by ${type}: ${value}`}
        onClick={() => onFilter({ type, value })}
        className={type === "domain" ? "max-w-72" : "max-w-50"}
      />
    );
  }

  return [
    {
      accessorKey: "requestTs",
      header: "Time",
      cell: ({ row }) => {
        const timestamp = row.original.requestTs;
        if (!timestamp) return null;
        // Display API timestamps in the browser's local timezone.
        const date = new Date(timestamp);
        return date.toLocaleString(undefined, {
          year: "2-digit",
          month: "numeric",
          day: "numeric",
          hour: "numeric",
          minute: "2-digit",
          second: "2-digit",
        });
      },
    },
    {
      accessorKey: "clientName",
      header: "Client Name",
      cell: ({ row: { original } }) =>
        filterCell("client", original.clientName?.trim() || original.clientIp),
    },
    {
      accessorKey: "questionName",
      header: "Domain",
      cell: ({ row }) => filterCell("domain", row.original.questionName),
    },
    {
      accessorKey: "questionType",
      header: "Type",
    },
    {
      accessorKey: "reason",
      header: "Reason",
      cell: ({ row }) => {
        const reason = row.original.reason;
        if (!reason) return null;

        const regex = /\((.*?)\)/;
        const match = regex.exec(reason);
        const tooltipText = match ? match[1] : null;
        const displayText = reason.replace(/\(.*?\)/, "").trim();

        const responseType = row.original.responseType;
        let tooltipContent = tooltipText;

        if (tooltipText) {
          if (responseType === "RESOLVED") {
            tooltipContent = `Resolved by: ${tooltipText}`;
          } else if (responseType === "BLOCKED") {
            tooltipContent = `Group: ${tooltipText}`;
          }
        }

        let badgeVariant: BadgeVariants = "outline";

        if (responseType === "BLOCKED") {
          badgeVariant = "destructive";
        } else if (responseType === "RESOLVED") {
          badgeVariant = "default";
        }

        const badge = <Badge variant={badgeVariant}>{displayText}</Badge>;

        if (!tooltipContent) {
          return badge;
        }

        return (
          <TooltipProvider>
            <Tooltip delayDuration={100}>
              <TooltipTrigger>{badge}</TooltipTrigger>
              <TooltipContent>
                <p>{tooltipContent}</p>
              </TooltipContent>
            </Tooltip>
          </TooltipProvider>
        );
      },
    },
    {
      accessorKey: "durationMs",
      header: "Duration",
      cell: ({ row }) => {
        const duration = row.original.durationMs;
        const responseType = row.original.responseType;
        const isLocalResponse =
          responseType === "CACHED" ||
          responseType === "HOSTSFILE" ||
          responseType === "CUSTOMDNS" ||
          responseType === "BLOCKED" ||
          responseType === "SPECIAL" ||
          responseType === "FILTERED" ||
          responseType === "NOTFQDN";

        if (duration == null) {
          return null;
        }

        if (duration === 0 && isLocalResponse) {
          return <span className="text-muted-foreground">—</span>;
        }

        return `${duration}ms`;
      },
    },
  ];
}
