import { useQuery } from "@tanstack/react-query";
import { api, ApiError } from "../api/client";
import type { User } from "../api/types";

/** The signed-in user; error 401 means "not signed in". */
export function useMe() {
  return useQuery({
    queryKey: ["me"],
    queryFn: () => api.get<User>("/auth/me"),
    retry: (count, err) => !(err instanceof ApiError && err.status === 401) && count < 2,
    staleTime: 5 * 60_000,
  });
}
