import { useQuery } from "@tanstack/react-query";
import { type TimeRange } from "~/lib/constants";
import {
  fetchTopDomains,
  fetchTopClients,
  fetchSearchDomains,
  fetchSearchClients,
} from "~/lib/api";
import { useDebounce } from "~/hooks/use-debounce";

export type FilterValue =
  { type: "domain"; value: string } | { type: "client"; value: string } | null;

interface DomainSuggestion {
  domain: string;
  count: number;
}

interface ClientSuggestion {
  client: string;
  count: number;
}

export interface FilterSuggestions {
  domains: DomainSuggestion[];
  clients: ClientSuggestion[];
}

interface FilterSuggestionOptions {
  /** Include domain suggestions (default true). */
  domains?: boolean;
  /** Include client suggestions (default true). */
  clients?: boolean;
}

export function useFilterSuggestions(
  search: string,
  range: TimeRange = "24h",
  options: FilterSuggestionOptions = {},
): FilterSuggestions {
  const includeDomains = options.domains ?? true;
  const includeClients = options.clients ?? true;
  const debouncedSearch = useDebounce(search, 300);
  const hasSearch = debouncedSearch.length > 0;

  // Disabled observers would keep shared requests alive after the last table leaves.
  const { data: topDomains } = useQuery({
    queryKey: ["top-list", "domains", range, "all"],
    queryFn: ({ signal }) => fetchTopDomains({ range, filter: "all" }, signal),
    subscribed: includeDomains && !hasSearch,
  });

  const { data: topClients } = useQuery({
    queryKey: ["top-list", "clients", range, "all"],
    queryFn: ({ signal }) => fetchTopClients({ range, filter: "all" }, signal),
    subscribed: includeClients && !hasSearch,
  });

  const { data: searchedDomains } = useQuery({
    queryKey: ["search-domains", range, debouncedSearch],
    queryFn: ({ signal }) =>
      fetchSearchDomains({ range, query: debouncedSearch, limit: 10 }, signal),
    subscribed: includeDomains && hasSearch,
  });

  const { data: searchedClients } = useQuery({
    queryKey: ["search-clients", range, debouncedSearch],
    queryFn: ({ signal }) =>
      fetchSearchClients({ range, query: debouncedSearch, limit: 10 }, signal),
    subscribed: includeClients && hasSearch,
  });

  const domains = hasSearch
    ? (searchedDomains ?? [])
    : (topDomains ?? []).slice(0, 5).map((item) => ({
        domain: item.domain,
        count: item.count,
      }));

  const clients = hasSearch
    ? (searchedClients ?? [])
    : (topClients ?? []).slice(0, 5).map((item) => ({
        client: item.client,
        count: item.count,
      }));

  return { domains, clients };
}
