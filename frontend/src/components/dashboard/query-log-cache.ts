import { type QueryClient } from "@tanstack/react-query";

export async function invalidateQueryLogs(
  queryClient: QueryClient,
): Promise<void> {
  await queryClient.cancelQueries({ queryKey: ["query-logs"] });
  await queryClient.invalidateQueries({ queryKey: ["query-logs"] });
}
