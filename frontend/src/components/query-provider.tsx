"use client";

import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";
import { UnauthorizedError } from "~/lib/auth";

export function QueryProvider({ children }: { children: ReactNode }) {
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: {
          mutations: {
            networkMode: "always",
            retry: false,
          },
          queries: {
            networkMode: "always",
            staleTime: 30_000,
            retry: (count, error) =>
              !(error instanceof UnauthorizedError) && count < 1,
          },
        },
      }),
  );

  return (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
}
