export interface DocumentFile {
  path: string;
  revision: string;
}

export interface Document extends DocumentFile {
  content: string;
}

export interface Comment {
  id: string;
  path: string;
  quote: string;
  body: string;
  status: "pending" | "accepted" | "rejected";
  stale?: boolean;
}

export interface Operation {
  id?: string;
  status: "idle" | "running" | "succeeded" | "failed";
  message?: string;
  commit?: string;
}

export interface State {
  workspace: string;
  files: DocumentFile[];
  comments: Comment[];
  operation: Operation;
  voice?: { available: boolean };
}

export class APIError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message);
  }
}

export async function request<T>(url: string, options: RequestInit = {}): Promise<T> {
  const headers = new Headers(options.headers);
  headers.set("Content-Type", "application/json");
  const response = await fetch(url, {
    ...options,
    credentials: "same-origin",
    headers,
  });
  if (!response.ok) {
    let message = `処理に失敗しました (${response.status})`;
    try {
      const body: { error?: string } = await response.json();
      if (body.error) message = body.error;
    } catch {
      // Keep the HTTP status when the server cannot return JSON.
    }
    throw new APIError(message, response.status);
  }
  if (response.status === 204) return undefined as T;
  return response.json() as Promise<T>;
}

export async function establishSession(): Promise<void> {
  const token = new URLSearchParams(window.location.hash.slice(1)).get("token");
  if (!token) return;
  await request("/api/session", { method: "POST", body: JSON.stringify({ token }) });
  window.history.replaceState(null, "", window.location.pathname + window.location.search);
}
