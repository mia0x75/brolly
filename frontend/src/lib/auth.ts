let sessionVersion = 0;
let sessionChanges: BroadcastChannel | undefined;
const sessionChangeListeners = new Set<() => void>();

function currentSessionVersion(): number {
  if (
    typeof window !== "undefined" &&
    !sessionChanges &&
    typeof window.BroadcastChannel === "function"
  ) {
    sessionChanges = new window.BroadcastChannel("brolly-session");
    sessionChanges.onmessage = ({ data }: MessageEvent<unknown>) => {
      if (data !== "changed") return;
      sessionVersion++;
      for (const listener of sessionChangeListeners) listener();
    };
  }
  return sessionVersion;
}

export function subscribeSessionChanges(listener: () => void): () => void {
  currentSessionVersion();
  sessionChangeListeners.add(listener);

  return () => {
    sessionChangeListeners.delete(listener);
  };
}

export class UnauthorizedError extends Error {
  constructor() {
    super("Your session has expired. Please sign in again.");
    this.name = "UnauthorizedError";
  }
}

// An outage does not confirm that the shared browser session has expired.
export function shouldSignOut(
  status: { enabled: boolean; authenticated: boolean } | undefined,
): boolean {
  return status ? status.enabled && !status.authenticated : false;
}

export function redirectToLogin(): void {
  if (typeof window === "undefined") return;
  const path = window.location.pathname;
  if (path !== "/login" && !path.startsWith("/login/")) {
    window.location.replace("/login/");
  }
}

export async function apiFetch(
  url: string,
  options: RequestInit = {},
): Promise<Response> {
  const headers = new Headers(options.headers);
  if (
    !["GET", "HEAD", "OPTIONS"].includes(
      (options.method ?? "GET").toUpperCase(),
    )
  )
    headers.set("X-Brolly-CSRF", "1");
  const version = currentSessionVersion();
  let response: Response;
  try {
    response = await fetch(url, {
      ...options,
      headers,
      cache: "no-store",
      credentials: "same-origin",
    });
  } catch (error) {
    if (!(error instanceof TypeError) || options.signal?.aborted) throw error;
    throw new Error(
      "Unable to reach the management server. Check the connection or HTTPS certificate and reload.",
      { cause: error },
    );
  }
  if (response.status === 401) {
    if (version === sessionVersion) {
      // Another tab may have replaced the shared cookie after this request began.
      const status = await fetchAuthStatus().catch(() => undefined);
      if (version === sessionVersion && status && shouldSignOut(status))
        redirectToLogin();
    }
    throw new UnauthorizedError();
  }
  if (!response.ok) {
    const contentType = response.headers
      .get("Content-Type")
      ?.split(";")[0]
      ?.trim()
      .toLowerCase();
    let message = "";
    if (contentType === "text/plain") {
      message = (await response.text().catch(() => "")).trim();
    } else if (contentType === "application/json") {
      const data: unknown = await response.json().catch(() => null);
      if (
        typeof data === "object" &&
        data !== null &&
        "error" in data &&
        typeof data.error === "string"
      ) {
        message = data.error;
      }
    }
    throw new Error(
      `HTTP ${response.status}: ${response.statusText}${message ? `: ${message}` : ""}`,
    );
  }
  return response;
}

export async function fetchAuthStatus(): Promise<{
  enabled: boolean;
  authenticated: boolean;
}> {
  const version = currentSessionVersion();
  try {
    const response = await fetch("/api/login", {
      cache: "no-store",
      credentials: "same-origin",
    });
    // Recheck the current session instead of publishing a previous session's status.
    if (version !== sessionVersion) return fetchAuthStatus();
    if (response.status === 401) {
      redirectToLogin();
      throw new UnauthorizedError();
    }
    if (!response.ok) throw new Error("Unable to check authentication status.");
    const data: unknown = await response.json();
    if (version !== sessionVersion) return fetchAuthStatus();
    if (
      typeof data !== "object" ||
      data === null ||
      !("enabled" in data) ||
      typeof data.enabled !== "boolean" ||
      !("authenticated" in data) ||
      typeof data.authenticated !== "boolean"
    ) {
      throw new Error("Invalid authentication status response.");
    }
    return { enabled: data.enabled, authenticated: data.authenticated };
  } catch (error) {
    if (!(error instanceof UnauthorizedError) && version !== sessionVersion)
      return fetchAuthStatus();
    throw error;
  }
}

export async function login(username: string, password: string): Promise<void> {
  currentSessionVersion();
  const response = await fetch("/api/login", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Brolly-Session": "cookie",
      "X-Brolly-CSRF": "1",
    },
    body: JSON.stringify({ username, password }),
    cache: "no-store",
    credentials: "same-origin",
  });
  if (response.status === 401) throw new Error("Invalid username or password.");
  if (response.status === 429) {
    throw new Error("Too many sign-in attempts. Please wait and try again.");
  }
  if (!response.ok)
    throw new Error("Sign-in is unavailable. Please try again.");
  if (response.status !== 204) throw new Error("Invalid sign-in response.");
  sessionVersion++;
  sessionChanges?.postMessage("changed");
}

export async function logout(): Promise<void> {
  const version = currentSessionVersion();
  await apiFetch("/api/logout", { method: "POST" });
  sessionChanges?.postMessage("changed");
  if (version !== sessionVersion) return;
  const logoutVersion = ++sessionVersion;
  const status = await fetchAuthStatus();
  if (logoutVersion === sessionVersion && shouldSignOut(status))
    redirectToLogin();
}
