"use client";

import { useEffect, useState, useRef, type KeyboardEvent } from "react";
import { X } from "lucide-react";
import { cn } from "~/lib/utils";
import { Button } from "~/components/ui/button";
import { Command, CommandInput } from "~/components/ui/command";
import {
  Popover,
  PopoverContent,
  PopoverAnchor,
} from "~/components/ui/popover";
import {
  useFilterSuggestions,
  type FilterValue,
} from "~/hooks/use-filter-suggestions";
import { FilterSelect } from "~/components/dashboard/filter-select";

export type QueryLogFilter = FilterValue;

interface QueryLogFilterComboboxProps {
  value: QueryLogFilter;
  onChange: (value: QueryLogFilter) => void;
}

export function QueryLogFilterCombobox({
  value,
  onChange,
}: QueryLogFilterComboboxProps) {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const inputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    // cmdk assumes an always-open palette; this input also remains visible when collapsed.
    inputRef.current?.setAttribute("aria-expanded", String(open));
  }, [open]);

  const suggestions = useFilterSuggestions(search);

  const handleSelect = (type: "domain" | "client", selectedValue: string) => {
    onChange({ type, value: selectedValue });
    setOpen(false);
    setSearch("");
  };

  const handleClear = () => {
    onChange(null);
    setSearch("");
    setOpen(true);
    inputRef.current?.focus();
  };

  const handleKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    if (
      e.ctrlKey ||
      e.metaKey ||
      e.altKey ||
      e.nativeEvent.isComposing ||
      e.nativeEvent.keyCode === 229
    ) {
      e.stopPropagation();
      return;
    }

    if (value && e.key !== "Tab") {
      e.preventDefault();
      if (e.key === "Backspace" || e.key === "Delete") {
        handleClear();
      } else if (e.key.length === 1) {
        onChange(null);
        setSearch(e.key);
        setOpen(true);
      }
      return;
    }

    if (e.key === "Escape") {
      setOpen(false);
    }
  };

  const displayValue = value
    ? `${value.type === "domain" ? "Domain" : "Client"}: ${value.value}`
    : "";

  return (
    <Command
      shouldFilter={false}
      label="Filter by domain or client"
      className="[&_[data-slot=command-input-wrapper]]:border-input h-auto flex-1 overflow-visible bg-transparent [&_[data-slot=command-input-wrapper]]:rounded-md [&_[data-slot=command-input-wrapper]]:border"
    >
      <Popover open={open} onOpenChange={setOpen}>
        <PopoverAnchor asChild>
          <div className="relative flex-1">
            <CommandInput
              name="queryLogFilter"
              aria-label="Filter by domain or client"
              ref={inputRef}
              placeholder="Filter by domain or client..."
              value={value ? displayValue : search}
              onValueChange={(next) => {
                if (value) onChange(null);
                setSearch(next);
                setOpen(true);
              }}
              onKeyDown={handleKeyDown}
              onFocus={() => setOpen(true)}
              className={cn("h-9 py-1 pr-6", value && "text-primary")}
            />
            {value && (
              <Button
                variant="ghost"
                size="icon"
                onClick={handleClear}
                onKeyDown={(event) => {
                  // Command handles Enter for options; preserve the button's native click.
                  if (event.key === "Enter") event.stopPropagation();
                }}
                className="text-muted-foreground hover:text-foreground absolute top-1/2 right-2.5 h-auto w-auto -translate-y-1/2 p-0.5"
                aria-label="Clear filter"
              >
                <X className="h-4 w-4" />
              </Button>
            )}
          </div>
        </PopoverAnchor>
        <PopoverContent
          className="w-[var(--radix-popover-trigger-width)] p-0"
          align="start"
          onOpenAutoFocus={(e) => e.preventDefault()}
          onCloseAutoFocus={(e) => e.preventDefault()}
          onInteractOutside={(e) => {
            if (e.detail.originalEvent.target === inputRef.current)
              e.preventDefault();
          }}
        >
          <FilterSelect
            value={value}
            suggestions={suggestions}
            search={search}
            onSelect={handleSelect}
          />
        </PopoverContent>
      </Popover>
    </Command>
  );
}
