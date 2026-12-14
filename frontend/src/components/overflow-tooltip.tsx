"use client";

import { useRef, useState } from "react";

import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "~/components/ui/tooltip";
import { Button } from "~/components/ui/button";
import { cn } from "~/lib/utils";

interface OverflowTooltipProps {
  text: string;
  className?: string;
  onClick: () => void;
  ariaLabel: string;
}

export function OverflowTooltip({
  text,
  className,
  onClick,
  ariaLabel,
}: OverflowTooltipProps) {
  const textRef = useRef<HTMLButtonElement>(null);
  const [isOpen, setIsOpen] = useState(false);

  const handleOpenChange = (nextOpen: boolean) => {
    const element = textRef.current;
    const isOverflowing =
      element !== null && element.scrollWidth > element.clientWidth;

    setIsOpen(nextOpen && isOverflowing);
  };

  return (
    <Tooltip open={isOpen} onOpenChange={handleOpenChange}>
      <TooltipTrigger asChild>
        <Button
          ref={textRef}
          type="button"
          variant="link"
          aria-label={ariaLabel}
          onClick={onClick}
          className={cn(
            "block h-auto cursor-pointer truncate p-0 text-left",
            className,
          )}
        >
          {text}
        </Button>
      </TooltipTrigger>
      <TooltipContent>
        <p>{text}</p>
      </TooltipContent>
    </Tooltip>
  );
}
