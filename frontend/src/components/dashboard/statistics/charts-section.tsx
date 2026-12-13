"use client";

import { useState } from "react";
import { TrendChart } from "./trend-chart";
import { TopListTable } from "./top-list-table";
import { TimeRangeSelector } from "./time-range-selector";
import { TopListsSection } from "./top-list";
import { type TimeRange } from "~/lib/constants";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "~/components/ui/select";
import { ListOrdered } from "lucide-react";

const ROWS_OPTIONS = [5, 10, 25, 50] as const;
type RowsOption = (typeof ROWS_OPTIONS)[number];

export function ChartsSection() {
  const [chartRange, setChartRange] = useState<TimeRange>("24h");
  const [topListsRange, setTopListsRange] = useState<TimeRange>("24h");
  const [rowsPerTable, setRowsPerTable] = useState<RowsOption>(10);

  const handleRowsChange = (value: string) => {
    setRowsPerTable(Number(value) as RowsOption);
  };

  return (
    <div className="space-y-6">
      <TrendChart range={chartRange} onRangeChange={setChartRange} />
      <TopListsSection
        description={
          topListsRange === "7d" || topListsRange === "30d"
            ? "Calendar days including today, in server time"
            : "Most active domains and clients"
        }
        icon={ListOrdered}
        controls={
          <div className="flex flex-wrap items-center gap-2 sm:justify-end">
            <div className="flex items-center gap-2">
              <span className="text-muted-foreground text-xs">Rows</span>
              <Select
                name="top-list-rows"
                value={String(rowsPerTable)}
                onValueChange={handleRowsChange}
              >
                <SelectTrigger
                  aria-label="Rows per top list"
                  size="sm"
                  className="w-18 text-xs"
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {ROWS_OPTIONS.map((option) => (
                    <SelectItem key={option} value={String(option)}>
                      {option}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <TimeRangeSelector
              value={topListsRange}
              onChange={setTopListsRange}
            />
          </div>
        }
      >
        <TopListTable
          type="domains"
          range={topListsRange}
          limit={rowsPerTable}
        />
        <TopListTable
          type="clients"
          range={topListsRange}
          limit={rowsPerTable}
        />
      </TopListsSection>
    </div>
  );
}
