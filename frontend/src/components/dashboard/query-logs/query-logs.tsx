"use client";

import { useQuery } from "@tanstack/react-query";
import { fetchQueryLogs } from "~/lib/api";
import { History, RefreshCw } from "lucide-react";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "~/components/ui/card";
import { Button } from "~/components/ui/button";
import { Input } from "~/components/ui/input";
import { useDebounce } from "~/hooks/use-debounce";
import {
  Tooltip,
  TooltipTrigger,
  TooltipContent,
} from "~/components/ui/tooltip";
import { Switch } from "~/components/ui/switch";
import { Label } from "~/components/ui/label";
import { useCallback, useEffect, useId, useMemo, useState } from "react";
import { DataTable } from "./data-table";
import { createQueryLogColumns } from "./columns";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "~/components/ui/select";
import {
  BROLLY_RESPONSE_TYPES,
  QUERY_LOG_DNS_RECORD_TYPES,
  isResponseType,
} from "~/lib/constants";
import {
  QueryLogFilterCombobox,
  type QueryLogFilter,
} from "./query-log-filter-combobox";
import { toast } from "sonner";

const RECORD_TYPE_DEBOUNCE_MS = 300;

export function QueryLogs() {
  const recordTypesId = useId();
  const [filter, setFilter] = useState<QueryLogFilter>(null);
  const [pageIndex, setPageIndex] = useState(0);
  // cursors[i] is the cursor used to fetch page i (page 0 starts at "").
  const [cursors, setCursors] = useState<string[]>([""]);
  const [responseTypeFilter, setResponseTypeFilter] = useState("ALL");
  const [questionTypeFilter, setQuestionTypeFilter] = useState("");
  const [pageSize, setPageSize] = useState(10);
  const [autoRefresh, setAutoRefresh] = useState(true);

  const resetPaging = useCallback(() => {
    setPageIndex(0);
    setCursors([""]);
  }, []);

  const handleFilterChange = useCallback(
    (value: QueryLogFilter) => {
      setFilter(value);
      resetPaging();
    },
    [resetPaging],
  );

  const columns = useMemo(
    () => createQueryLogColumns(handleFilterChange),
    [handleFilterChange],
  );

  const handleResponseTypeChange = (value: string) => {
    setResponseTypeFilter(value);
    resetPaging();
  };

  const handleQuestionTypeChange = (value: string) => {
    setQuestionTypeFilter(value);
    resetPaging();
  };

  const handlePageSizeChange = (value: number) => {
    setPageSize(value);
    resetPaging();
  };

  const search = filter?.type === "domain" ? filter.value : undefined;
  const client = filter?.type === "client" ? filter.value : undefined;
  const responseType = isResponseType(responseTypeFilter)
    ? responseTypeFilter
    : undefined;
  const normalizedQuestionType = questionTypeFilter.trim().toUpperCase();
  const questionType =
    useDebounce(normalizedQuestionType, RECORD_TYPE_DEBOUNCE_MS) || undefined;
  const isQuestionTypePending = normalizedQuestionType !== (questionType ?? "");
  const cursor = cursors[pageIndex] ?? "";
  const searchParams = {
    search,
    client,
    limit: pageSize,
    cursor,
    responseType,
    questionType,
  };

  const {
    data: queryLogsData,
    isFetching: isFetchingLogs,
    isLoading: isLoadingLogs,
    isPlaceholderData: isPlaceholderLogs,
    refetch,
    error,
  } = useQuery({
    queryKey: ["query-logs", searchParams],
    // Recheck the first page even when a recently selected filter is cached.
    ...(filter && !cursor && { staleTime: 0 }),
    queryFn: ({ signal }) => fetchQueryLogs(searchParams, signal),
    placeholderData: (previousData) => {
      if (previousData === undefined) {
        return undefined;
      }

      return {
        items: [],
        nextCursor: previousData.nextCursor,
        hasMore: previousData.hasMore,
      };
    },
    refetchOnWindowFocus: autoRefresh,
    refetchInterval: autoRefresh ? 30_000 : false,
  });

  const handleAutoRefreshChange = (enabled: boolean) => {
    setAutoRefresh(enabled);
    if (enabled) {
      void refetch();
    }
  };

  useEffect(() => {
    if (error) {
      toast.error("Failed to fetch query logs", {
        description: error.message,
        id: "query-logs-error",
      });
    } else {
      toast.dismiss("query-logs-error");
    }
  }, [error]);

  const showLogsLoading = isLoadingLogs || isPlaceholderLogs;

  const goNext = () => {
    const next = queryLogsData?.nextCursor;
    if (isQuestionTypePending || isFetchingLogs || isPlaceholderLogs || !next) {
      return;
    }

    setCursors((previous) => {
      const copy = previous.slice(0, pageIndex + 1);
      copy[pageIndex + 1] = next;

      return copy;
    });
    setPageIndex((index) => index + 1);
  };

  const goFirst = () => {
    setPageIndex(0);
  };

  const goPrev = () => {
    setPageIndex((index) => Math.max(0, index - 1));
  };

  const haveNext =
    !isQuestionTypePending &&
    !isFetchingLogs &&
    !isPlaceholderLogs &&
    (queryLogsData?.hasMore ?? false);

  return (
    <Card>
      <CardHeader>
        <div className="flex w-full flex-row items-center justify-between">
          <div className="flex min-w-0 flex-1 flex-col gap-1">
            <CardTitle className="flex items-center gap-2">
              <History className="h-5 w-5" />
              Query Logs
            </CardTitle>
            <CardDescription>
              View the DNS query logs processed by the server
            </CardDescription>
          </div>
          <div className="flex h-full items-center justify-center gap-4 pl-4">
            <div className="flex items-center gap-2">
              <Label
                htmlFor="auto-refresh"
                className="text-muted-foreground text-sm"
              >
                Auto
              </Label>
              <Tooltip disableHoverableContent>
                <TooltipTrigger asChild>
                  <span className="inline-flex">
                    <Switch
                      id="auto-refresh"
                      checked={autoRefresh}
                      onCheckedChange={handleAutoRefreshChange}
                    />
                  </span>
                </TooltipTrigger>
                <TooltipContent sideOffset={4}>
                  Auto-refresh (every 30s)
                </TooltipContent>
              </Tooltip>
            </div>
            <Tooltip>
              <TooltipTrigger asChild>
                <Button
                  variant="ghost"
                  size="icon"
                  onClick={() => refetch()}
                  disabled={isFetchingLogs}
                  aria-label="Refresh"
                >
                  <RefreshCw className={isFetchingLogs ? "animate-spin" : ""} />
                </Button>
              </TooltipTrigger>
              <TooltipContent sideOffset={4}>Refresh</TooltipContent>
            </Tooltip>
          </div>
        </div>
        <div className="mt-4 flex flex-col gap-2 sm:flex-row sm:items-center">
          <QueryLogFilterCombobox
            value={filter}
            onChange={handleFilterChange}
          />
          <div className="grid grid-cols-2 gap-2 sm:flex sm:items-center">
            <Select
              name="query-log-response-type"
              value={responseTypeFilter}
              onValueChange={handleResponseTypeChange}
            >
              <SelectTrigger
                aria-label="Response reason"
                className="w-full sm:w-36"
              >
                <SelectValue placeholder="Response" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="ALL">All Reasons</SelectItem>
                {BROLLY_RESPONSE_TYPES.map((type) => (
                  <SelectItem key={type} value={type}>
                    {type}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Input
              name="query-log-question-type"
              aria-label="DNS record type"
              placeholder="All Types"
              title="DNS record type (e.g. HTTPS or PTR)"
              autoComplete="off"
              autoCorrect="off"
              autoCapitalize="none"
              spellCheck={false}
              list={recordTypesId}
              value={questionTypeFilter}
              onChange={(event) => handleQuestionTypeChange(event.target.value)}
              className="w-full sm:w-28"
            />
            <datalist id={recordTypesId}>
              {QUERY_LOG_DNS_RECORD_TYPES.map((type) => (
                <option key={type} value={type} />
              ))}
            </datalist>
          </div>
        </div>
      </CardHeader>
      <CardContent>
        {error && (
          <p role="alert" className="text-destructive mb-4 text-sm">
            Failed to fetch query logs. Use Refresh to try again.
            {queryLogsData && " Previously loaded results are shown below."}
          </p>
        )}
        {error && !queryLogsData && pageIndex > 0 && (
          <Button type="button" variant="outline" size="sm" onClick={goFirst}>
            Return to first page
          </Button>
        )}
        {(!error || queryLogsData) && (
          <DataTable
            columns={columns}
            data={queryLogsData?.items ?? []}
            pageIndex={pageIndex}
            haveNext={haveNext}
            onFirst={goFirst}
            onPrev={goPrev}
            onNext={goNext}
            pageSize={pageSize}
            onPageSizeChange={handlePageSizeChange}
            isLoading={showLogsLoading}
          />
        )}
      </CardContent>
    </Card>
  );
}
