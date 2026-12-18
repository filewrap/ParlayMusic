// Ported from Parlay web/lib/api.ts, re-pointed at the unified
// backend gateway (same origin by default; ?api= overrides for
// dev). Added: rooms list/create + ML picks (step 4 surface).
import type { ApiErrorDetail, Auth, Collection, Discovery, DiscoveryTrack, Genre, LibraryTrack, PendingReentry, SleepTimer, Snapshot, Track } from "./types";

export class ApiError extends Error {
  constructor(
    public status: number,
    public detail: ApiErrorDetail,
  ) {
    super(
      typeof detail === "string"
        ? detail
        : detail?.message || detail?.code || `Request failed (${status})`,
    );
  }
  get snapshot(): Snapshot | undefined {
    return typeof this.detail === "object" ? this.detail.snapshot : undefined;
  }
  get code(): string | undefined {
    return typeof this.detail === "object" ? this.detail.code : undefined;
  }
}

export function devApiOrigin(search: string, dev: boolean) {
  if (!dev) return "";
  try {
    const url = new URL(new URLSearchParams(search).get("api") || "");
    if (!["http:", "https:"].includes(url.protocol) ||
        !["127.0.0.1", "localhost", "[::1]"].includes(url.hostname) ||
        url.username || url.password || url.pathname !== "/" || url.search || url.hash)
      return "";
    return url.origin;
  } catch { return ""; }
}

// A launch URL must never redirect signed Telegram initData or a bearer
// token off-origin. The override is strictly loopback and development only.
export const backendUrl =
  typeof window === "undefined" ? "" : devApiOrigin(window.location.search, import.meta.env.DEV);

export async function parseResponse(response: Response) {
  const body = await response.json().catch(() => null);
  if (!response.ok) {
    const detail = body?.error ?? body?.detail ?? body ?? {};
    throw new ApiError(response.status, detail);
  }
  if (body === null) throw new ApiError(response.status, "Server returned an invalid response.");
  return body;
}

export async function authenticate(initData: string): Promise<Auth> {
  return parseResponse(
    await fetch(`${backendUrl}/api/auth`, {
      method: "POST",
      redirect: "error",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ init_data: initData }),
    }),
  );
}

export function client(token: string) {
  const request = async (path: string, init: RequestInit = {}) =>
    parseResponse(
      await fetch(`${backendUrl}${path}`, {
        ...init,
        redirect: "error",
        headers: {
          "Content-Type": "application/json",
          Authorization: `Bearer ${token}`,
          ...init.headers,
        },
      }),
    );
  const actionRequest = (
    roomId: string,
    revision: number,
    action: string,
    payload: Record<string, unknown> = {},
  ) =>
    request(`/api/rooms/${encodeURIComponent(roomId)}/actions`, {
      method: "POST",
      body: JSON.stringify({
        action_id: crypto.randomUUID(),
        expected_revision: revision,
        action,
        payload,
      }),
    });
  return {
    rooms: (): Promise<{ rooms: Snapshot[] }> => request("/api/rooms"),
    createRoom: (duration = 7200): Promise<Snapshot> =>
      request("/api/rooms", { method: "POST", body: JSON.stringify({ duration }) }),
    join: (roomId: string, password?: string): Promise<Snapshot> =>
      request(`/api/rooms/${encodeURIComponent(roomId)}/join`, {
        method: "POST",
        body: JSON.stringify({ password: password ?? "" }),
      }),
    snapshot: (roomId: string): Promise<Snapshot> =>
      request(`/api/rooms/${encodeURIComponent(roomId)}`),
    action: (
      roomId: string,
      revision: number,
      action: string,
      payload: Record<string, unknown> = {},
    ): Promise<Snapshot> => actionRequest(roomId, revision, action, payload),
    requestReentry: (roomId: string): Promise<PendingReentry> =>
      actionRequest(roomId, 0, "request_reentry"),
    search: (query: string): Promise<{ tracks: Track[] }> =>
      request(`/api/search?q=${encodeURIComponent(query)}`),
    ticket: (roomId: string): Promise<{ ticket: string }> =>
      request("/api/ws-ticket", {
        method: "POST",
        body: JSON.stringify({ room_id: roomId }),
      }),
    mlPicks: (): Promise<{ recommendations: Track[]; status: string }> =>
      request("/api/ml/picks"),
    compass: (): Promise<{ recommendations: Track[] }> => request("/api/compass"),
    compassPreferences: (payload: {
      enabled: boolean;
      count: number;
      quiet_start: number | null;
      quiet_end: number | null;
      timezone: string;
    }) =>
      request("/api/compass/preferences", {
        method: "POST",
        body: JSON.stringify(payload),
      }),
    compassFeedback: (track_id: string, positive: boolean, event_id: string) =>
      request("/api/compass/feedback", {
        method: "POST",
        body: JSON.stringify({ track_id, positive, event_id }),
      }),
    compassReset: () => request("/api/compass/reset", { method: "POST", body: "{}" }),
    compassDelete: () => request("/api/compass/delete", { method: "POST", body: "{}" }),
    discovery: (): Promise<Discovery> => request("/api/discovery"),
    collection: (
      kind: string,
      id: string,
    ): Promise<{ collection: Collection; tracks: DiscoveryTrack[] }> =>
      request(`/api/collections/${encodeURIComponent(kind)}/${encodeURIComponent(id)}`),
    genres: (): Promise<{ genres: Genre[] }> => request("/api/genres"),
    genreTracks: (id: string): Promise<{ tracks: DiscoveryTrack[] }> =>
      request(`/api/genres/${encodeURIComponent(id)}/tracks`),
    favorites: (): Promise<{ favorites: LibraryTrack[] }> => request("/api/favorites"),
    setFavorite: (track: LibraryTrack, favorite: boolean): Promise<{ favorites: LibraryTrack[] }> =>
      request("/api/favorites", { method: "POST", body: JSON.stringify({ track, favorite }) }),
    recent: (): Promise<{ recent: LibraryTrack[] }> => request("/api/recent"),
    addRecent: (track: LibraryTrack): Promise<{ recent: LibraryTrack[] }> =>
      request("/api/recent", { method: "POST", body: JSON.stringify({ track }) }),
    // TODO1-D MiniApp chat/members/admin/DM.
    chat: (op: string, body: Record<string, unknown>) =>
      request(`/api/chat/${op}`, { method: "POST", body: JSON.stringify(body) }),
    sleep: (roomId: string): Promise<{ sleep: SleepTimer | null }> =>
      request(`/api/sleep?room_id=${encodeURIComponent(roomId)}`),
    setSleep: (roomId: string, minutes: number): Promise<{ sleep: SleepTimer | null }> =>
      request("/api/sleep", {
        method: "POST",
        body: JSON.stringify({ room_id: roomId, minutes }),
      }),
  };
}

export function websocketUrl(roomId: string, ticket: string) {
  const base = new URL(backendUrl || window.location.origin);
  base.protocol = base.protocol === "https:" ? "wss:" : "ws:";
  base.pathname = `/api/rooms/${encodeURIComponent(roomId)}/ws`;
  base.search = new URLSearchParams({ ticket }).toString();
  return base.toString();
}

export function roomCandidate(startParam?: string | null) {
  if (startParam) return startParam;
  return new URLSearchParams(window.location.search).get("room") || "";
}

export function quietHour(value: string): number | null {
  if (!value) return null;
  const match = /^(\d{2}):\d{2}$/.exec(value);
  if (!match) return null;
  const hour = Number(match[1]);
  return hour >= 0 && hour <= 23 ? hour : null;
}

// Exact-id queue query (ParvatiMusic Mini App re-check, step 7):
// a tapped search/pick result must queue THAT track, never a
// fresh title search that can land on a different upload. Prefer
// the YouTube id, then the canonical source URL, then the track
// id; title search is the last resort only.
export function trackQuery(track: Track): string {
  if (track.youtube_id) return `https://www.youtube.com/watch?v=${track.youtube_id}`;
  if (track.source_url) return track.source_url;
  if (track.id) return track.id;
  return track.title;
}
