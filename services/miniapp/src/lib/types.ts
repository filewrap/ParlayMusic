// Ported from Parlay web/lib/types.ts (snapshot contract is
// backend-go/internal/listenroom Snapshot JSON).
export type UserId = string | number;
export type Role = "owner" | "moderator" | "participant";
export type RoomState = "active" | "recovering" | "ended";
export type Track = {
  id: string;
  title: string;
  source_url: string;
  youtube_id?: string;
  duration?: number;
  artist?: string;
  thumbnail?: string;
};
export type Member = {
  user_id: UserId;
  first_name: string;
  photo_url?: string;
  role: Role;
  avatar?: string;
  outfit?: string;
};
export type Presence = { user_id: UserId; x: number; z: number; rotation: number };
export type Snapshot = {
  id: string;
  kind: "personal" | "group";
  owner_id: UserId;
  chat_id: number | null;
  revision: number;
  state: RoomState;
  expires_at: number | null;
  settings: {
    capacity: number;
    password_required: boolean;
    owner_lock: boolean;
    queue_all: boolean;
    theme: string;
    tv_size: string;
  };
  members: Member[];
  pending_reentry: UserId[];
  playback: {
    track: Track | null;
    status: "idle" | "playing" | "paused";
    position_seconds: number;
    server_time: number;
    queue: Track[];
  };
  permissions: {
    manage_settings: boolean;
    queue: boolean;
    control: boolean;
    moderate: boolean;
    close: boolean;
  };
};
export type PendingReentry = { status: "pending" };
export type Auth = {
  token: string;
  expires_at: number;
  user: { id: number; first_name: string; photo_url?: string };
  start_param: string | null;
};
export type ApiErrorDetail =
  | string
  | { message?: string; code?: string; snapshot?: Snapshot; [key: string]: unknown };
export type ConnectionState = "connecting" | "online" | "reconnecting" | "offline";

export function asUserId(value: UserId): number {
  const parsed = typeof value === "number" ? value : Number(value);
  if (!Number.isSafeInteger(parsed)) throw new Error("Invalid user identifier");
  return parsed;
}

export type TelegramWebApp = {
  initData: string;
  colorScheme?: "light" | "dark";
  themeParams?: Record<string, string>;
  ready(): void;
  expand(): void;
  disableVerticalSwipes?(): void;
  onEvent?(event: string, cb: () => void): void;
  offEvent?(event: string, cb: () => void): void;
  HapticFeedback?: { impactOccurred(style: string): void };
};

declare global {
  interface Window {
    Telegram?: { WebApp: TelegramWebApp };
    YT?: {
      Player: new (element: HTMLElement, options: unknown) => YouTubePlayer;
      PlayerState: { PLAYING: number; PAUSED: number };
    };
    onYouTubeIframeAPIReady?: () => void;
  }
}
export type YouTubePlayer = {
  playVideo(): void;
  pauseVideo(): void;
  seekTo(seconds: number, allowSeekAhead: boolean): void;
  mute(): void;
  unMute(): void;
  setVolume(volume: number): void;
  getCurrentTime(): number;
  destroy(): void;
};

// Discovery / library (port group C items 22/23/24). Backend:
// httpapi/miniapp_library.go over the public Deezer API.
export type Collection = {
  kind: "album" | "playlist" | "artist";
  id: string;
  title: string;
  artist?: string;
  thumbnail?: string;
  url?: string;
  track_count?: number;
  source: string;
};
export type DiscoveryTrack = {
  id: string;
  title: string;
  artist?: string;
  thumbnail?: string;
  url?: string;
  duration_sec?: number;
  source: string;
};
export type Discovery = {
  trending: DiscoveryTrack[];
  latest: Collection[];
  albums: Collection[];
  artists: Collection[];
};
export type Genre = { id: string; name: string; thumbnail?: string };
export type LibraryTrack = {
  id: string;
  title: string;
  artist?: string;
  thumbnail?: string;
  source_url?: string;
  youtube_id?: string;
  duration?: number;
  source?: string;
  at: number;
};
export type SleepTimer = { user_id: number; room_id: string; deadline_unix: number };
