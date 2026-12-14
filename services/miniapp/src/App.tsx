// Parlay Mini App (step 4): PRIMARY 2D liquid-glass music player
// (now playing, queue, controls, search, rooms list, ML picks),
// Telegram theme-aware, initData-validated, WS-synced (no
// polling). The 3D room scene (Parlay web/ port) is a
// click-to-view mode inside the same app, never the default.
// Room logic ported from Parlay web/components/room-app.tsx.
import {
  FormEvent,
  Suspense,
  lazy,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  Box,
  Check,
  ChevronRight,
  Compass,
  Crown,
  Heart,
  Library,
  Moon,
  LoaderCircle,
  LogOut,
  Pause,
  Play,
  Plus,
  Radio,
  RefreshCw,
  Search,
  Settings,
  Shield,
  SkipForward,
  Sparkles,
  ThumbsDown,
  UserRound,
  Users,
  WifiOff,
  X,
} from "lucide-react";
import { ApiError, authenticate, client, quietHour, roomCandidate, trackQuery, websocketUrl } from "./lib/api";
import { authoritativePosition, formatTime } from "./lib/timeline";
import type {
  Auth,
  Collection,
  ConnectionState,
  Discovery,
  DiscoveryTrack,
  Genre,
  LibraryTrack,
  Presence,
  Snapshot,
  Track,
} from "./lib/types";
import YouTubePlayerView from "./components/YouTubePlayer";
import ChatPanel from "./components/ChatPanel";

const RoomScene = lazy(() => import("./components/RoomScene"));

const avatars = ["round", "tall", "soft"];
const outfits = ["violet", "coral", "mint", "gold"];
const themes = ["default", "midnight", "sunset", "forest"];
const errorText = (error: unknown) =>
  error instanceof Error ? error.message : "Something went wrong";

function applyTelegramTheme() {
  const tg = window.Telegram?.WebApp;
  if (!tg) return;
  const root = document.documentElement;
  root.dataset.scheme = tg.colorScheme || "dark";
  const params = tg.themeParams || {};
  const map: Record<string, string> = {
    bg_color: "--tg-bg",
    text_color: "--tg-text",
    hint_color: "--tg-hint",
    link_color: "--tg-link",
    button_color: "--tg-button",
    button_text_color: "--tg-button-text",
    secondary_bg_color: "--tg-secondary-bg",
  };
  for (const [key, cssVar] of Object.entries(map)) {
    if (params[key]) root.style.setProperty(cssVar, params[key]);
  }
}

export default function App() {
  const [auth, setAuth] = useState<Auth | null>(null);
  const token = useRef("");
  const [roomId, setRoomId] = useState("");
  const [rooms, setRooms] = useState<Snapshot[]>([]);
  const [snapshot, setSnapshot] = useState<Snapshot | null>(null);
  const [presence, setPresence] = useState<Presence[]>([]);
  const [connection, setConnection] = useState<ConnectionState>("connecting");
  const [error, setError] = useState("");
  const [password, setPassword] = useState("");
  const [joinId, setJoinId] = useState("");
  const [reentryRequired, setReentryRequired] = useState(false);
  const [reentryPending, setReentryPending] = useState(false);
  const [panel, setPanel] = useState<"queue" | "people" | "settings" | "picks" | "library">("queue");
  // Discovery + library (items 22/23/24).
  const [discovery, setDiscovery] = useState<Discovery | null>(null);
  const [favorites, setFavorites] = useState<LibraryTrack[]>([]);
  const [recent, setRecent] = useState<LibraryTrack[]>([]);
  const [genres, setGenres] = useState<Genre[]>([]);
  const [genreName, setGenreName] = useState("");
  const [genreTracks, setGenreTracks] = useState<DiscoveryTrack[]>([]);
  const [albumPage, setAlbumPage] = useState<{ collection: Collection; tracks: DiscoveryTrack[] } | null>(null);
  const [sleepDeadline, setSleepDeadline] = useState<number | null>(null);
  const pendingQueue = useRef<string[]>([]);
  const lastRecentId = useRef("");
  const [query, setQuery] = useState("");
  const [results, setResults] = useState<Track[]>([]);
  const [picks, setPicks] = useState<Track[]>([]);
  const [picksStatus, setPicksStatus] = useState("");
  const [compassEnabled, setCompassEnabled] = useState(false);
  const [quiet, setQuiet] = useState({ start: "22:00", end: "08:00", count: 5 });
  const [reduced, setReduced] = useState(false);
  const [show3d, setShow3d] = useState(false);
  const [, setTick] = useState(0);
  const socket = useRef<WebSocket | null>(null);
  const reconnect = useRef<number | undefined>(undefined);
  const moveSent = useRef(0);
  const moveSeq = useRef(0);
  const api = useMemo(() => (token.current ? client(token.current) : null), [auth]);
  const ownId = String(auth?.user.id ?? "");
  const disabled = connection !== "online" || snapshot?.state !== "active";

  const freshAuth = useCallback(async () => {
    const initData = window.Telegram?.WebApp.initData || "";
    if (!initData) throw new Error("Open this Mini App from Telegram to authenticate.");
    const session = await authenticate(initData);
    token.current = session.token;
    setAuth(session);
    return session;
  }, []);

  const loadLibrary = useCallback(async () => {
    if (!token.current) return;
    const activeApi = client(token.current);
    // Each rail/list is best-effort on its own: one failing source
    // must not blank the rest of the home screen.
    activeApi.discovery().then(setDiscovery).catch(() => {});
    activeApi.favorites().then((o) => setFavorites(o.favorites)).catch(() => {});
    activeApi.recent().then((o) => setRecent(o.recent)).catch(() => {});
    activeApi.genres().then((o) => setGenres(o.genres)).catch(() => {});
  }, []);

  const loadRooms = useCallback(async () => {
    if (!token.current) return;
    try {
      setRooms((await client(token.current).rooms()).rooms);
    } catch {
      // Rooms list is best-effort on the home screen; the room
      // view surfaces real errors.
    }
  }, []);

  useEffect(() => {
    const telegram = window.Telegram?.WebApp;
    telegram?.ready();
    telegram?.expand();
    telegram?.disableVerticalSwipes?.();
    applyTelegramTheme();
    telegram?.onEvent?.("themeChanged", applyTelegramTheme);
    setReduced(
      window.matchMedia("(prefers-reduced-motion: reduce)").matches ||
        (navigator.hardwareConcurrency || 8) <= 4,
    );
    freshAuth()
      .then((session) => {
        const candidate = roomCandidate(session.start_param);
        setRoomId(candidate);
        if (!candidate) {
          setConnection("online");
          void loadRooms();
        }
        void loadLibrary();
      })
      .catch((e) => {
        setError(errorText(e));
        setConnection("offline");
      });
    return () => {
      token.current = "";
      socket.current?.close();
      if (reconnect.current) clearTimeout(reconnect.current);
    };
  }, [freshAuth, loadRooms, loadLibrary]);

  // Local 1s render tick for the progress bar only — state itself
  // is WS-synced, never polled.
  useEffect(() => {
    const id = window.setInterval(() => setTick((v) => v + 1), 1000);
    return () => window.clearInterval(id);
  }, []);

  const connect = useCallback(
    async (id: string) => {
      if (!id || !token.current) return;
      setConnection((current) => (current === "online" ? "reconnecting" : "connecting"));
      setError("");
      try {
        const activeApi = client(token.current);
        const current = await activeApi.snapshot(id);
        setSnapshot(current);
        const { ticket } = await activeApi.ticket(id);
        socket.current?.close();
        const ws = new WebSocket(websocketUrl(id, ticket));
        socket.current = ws;
        ws.onopen = () => setConnection("online");
        ws.onmessage = (event) => {
          const message = JSON.parse(event.data);
          if (message.type === "snapshot")
            setSnapshot((old) =>
              !old || message.snapshot.revision >= old.revision ? message.snapshot : old,
            );
          if (message.type === "presence") setPresence(message.players);
        };
        ws.onclose = () => {
          setConnection("reconnecting");
          reconnect.current = window.setTimeout(() => connect(id), 1500);
        };
        ws.onerror = () => ws.close();
      } catch (e) {
        if (e instanceof ApiError && e.status === 401) {
          try {
            await freshAuth();
            reconnect.current = window.setTimeout(() => connect(id), 100);
            return;
          } catch {
            setError("Telegram authentication expired. Close and relaunch the Mini App.");
          }
        } else if (e instanceof ApiError && e.status === 403 && e.code === "reentry_required") {
          setReentryRequired(true);
          setError("");
        } else if (e instanceof ApiError && e.status === 403 && e.code === "not_admitted") {
          setError("");
        } else setError(errorText(e));
        setConnection("offline");
      }
    },
    [freshAuth],
  );

  useEffect(() => {
    if (auth && roomId) connect(roomId);
  }, [auth, roomId, connect]);

  const openRoom = (id: string) => {
    setSnapshot(null);
    setReentryRequired(false);
    setReentryPending(false);
    setShow3d(false);
    setRoomId(id);
  };

  const createRoom = async () => {
    if (!api) return;
    try {
      const created = await api.createRoom(7200);
      openRoom(created.id);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const join = async (event: FormEvent) => {
    event.preventDefault();
    if (!api || !roomId) return;
    try {
      setReentryRequired(false);
      setSnapshot(await api.join(roomId, password || undefined));
      await connect(roomId);
    } catch (e) {
      if (e instanceof ApiError && e.status === 403 && e.code === "reentry_required") {
        setReentryRequired(true);
        setError("");
      } else setError(errorText(e));
    }
  };

  const requestReentry = async () => {
    if (!api || !roomId || reentryPending) return;
    try {
      setError("");
      const result = await api.requestReentry(roomId);
      if (result.status === "pending") {
        setReentryPending(true);
        setReentryRequired(false);
      }
    } catch (e) {
      setError(errorText(e));
    }
  };

  const act = async (action: string, payload: Record<string, unknown> = {}) => {
    if (!api || !snapshot) return;
    try {
      setError("");
      const next = await api.action(roomId, snapshot.revision, action, payload);
      setSnapshot(next);
      if (action === "leave" || action === "close") {
        socket.current?.close();
        setSnapshot(null);
        setRoomId("");
        setConnection("online");
        void loadRooms();
      }
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) {
        setError("The room changed. The latest snapshot is shown. Review and try again.");
        if (e.snapshot) setSnapshot(e.snapshot);
        else
          try {
            setSnapshot(await api.snapshot(roomId));
          } catch {
            /* WS will resync */
          }
      } else if (e instanceof ApiError && e.status === 401)
        setError("Authentication expired. Close and relaunch the Mini App if automatic sign-in does not recover.");
      else setError(errorText(e));
    }
  };

  const search = async (event: FormEvent) => {
    event.preventDefault();
    if (!api || !query.trim()) return;
    try {
      setResults((await api.search(query.trim())).tracks);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const sendMove = (position: Presence) => {
    const now = performance.now();
    if (now - moveSent.current < 100 || socket.current?.readyState !== WebSocket.OPEN)
      return;
    moveSent.current = now;
    moveSeq.current += 1;
    socket.current.send(
      JSON.stringify({
        type: "move",
        x: position.x,
        z: position.z,
        rotation: position.rotation,
        seq: moveSeq.current,
      }),
    );
  };

  const loadPicks = async () => {
    setPanel("picks");
    if (!api) return;
    try {
      const out = await api.mlPicks();
      setPicks(out.recommendations);
      setPicksStatus(out.status);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const queueQuery = (artist: string | undefined, title: string) =>
    artist ? `${artist} - ${title}` : title;

  // Home tap-to-play: create a room, queue once its snapshot lands.
  const playFromHome = async (queries: string[]) => {
    if (!api || queries.length === 0) return;
    try {
      pendingQueue.current = queries;
      const created = await api.createRoom(7200);
      openRoom(created.id);
    } catch (e) {
      pendingQueue.current = [];
      setError(errorText(e));
    }
  };

  const openCollection = async (c: Collection) => {
    if (!api) return;
    try {
      setAlbumPage(await api.collection(c.kind, c.id));
    } catch (e) {
      setError(errorText(e));
    }
  };

  const openGenre = async (genre: Genre) => {
    if (!api) return;
    try {
      setGenreName(genre.name);
      setGenreTracks((await api.genreTracks(genre.id)).tracks);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const toggleFavorite = async (track: LibraryTrack) => {
    if (!api) return;
    const isFav = favorites.some((f) => f.id === track.id);
    try {
      setFavorites((await api.setFavorite(track, !isFav)).favorites);
    } catch (e) {
      setError(errorText(e));
    }
  };

  const setSleep = async (minutes: number) => {
    if (!api || !roomId) return;
    try {
      const out = await api.setSleep(roomId, minutes);
      setSleepDeadline(out.sleep ? out.sleep.deadline_unix : null);
    } catch (e) {
      setError(errorText(e));
    }
  };

  // Queue pending home picks when the new room's snapshot arrives,
  // one action per revision (queue_add is revision-checked).
  useEffect(() => {
    if (!snapshot || pendingQueue.current.length === 0) return;
    const [next, ...rest] = pendingQueue.current;
    pendingQueue.current = rest;
    void act("queue_add", { query: next });
    // act is re-created per render; snapshot revision drives the loop.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [snapshot?.revision]);

  // Recently-played: report each track that starts in this room.
  useEffect(() => {
    const track = snapshot?.playback.track;
    if (!api || !track || snapshot?.playback.status !== "playing") return;
    if (lastRecentId.current === track.id) return;
    lastRecentId.current = track.id;
    api
      .addRecent({
        id: track.id,
        title: track.title,
        artist: track.artist,
        thumbnail: track.thumbnail,
        source_url: track.source_url,
        youtube_id: track.youtube_id,
        duration: track.duration,
        source: "room",
        at: 0,
      })
      .then((o) => setRecent(o.recent))
      .catch(() => {});
  }, [api, snapshot?.playback.track?.id, snapshot?.playback.status]);

  // Sleep timer state for the open room.
  useEffect(() => {
    if (!api || !roomId) return;
    api
      .sleep(roomId)
      .then((o) => setSleepDeadline(o.sleep ? o.sleep.deadline_unix : null))
      .catch(() => {});
  }, [api, roomId]);

  // --- Home: rooms list (no room selected) ---
  if (!roomId) {
    return (
      <main className="shell">
        <header className="topbar">
          <div>
            <h1>Parlay</h1>
            <p className="muted small">
              {auth ? `Listening as ${auth.user.first_name}` : "Authenticating…"}
            </p>
          </div>
          <span className={`badge ${connection === "online" ? "badge-live" : "badge-warn"}`}>
            {connection}
          </span>
        </header>
        {error && <ErrorBanner error={error} clear={() => setError("")} />}
        <section className="glass card">
          <h2>Your rooms</h2>
          {rooms.length === 0 && (
            <p className="muted">
              {auth ? "No active rooms yet. Create one and share the room link." : "Loading…"}
            </p>
          )}
          <div className="room-list">
            {rooms.map((room) => (
              <button key={room.id} className="room-row" onClick={() => openRoom(room.id)}>
                <span className="room-row-main">
                  <strong>{room.kind === "group" ? "Group room" : "Personal room"}</strong>
                  <span className="muted small">
                    {room.playback.track?.title || "Nothing playing"} · {room.members.length}/
                    {room.settings.capacity} listening
                  </span>
                </span>
                <ChevronRight size={18} />
              </button>
            ))}
          </div>
          <button className="primary wide" disabled={!auth} onClick={createRoom}>
            <Plus size={18} /> Create a room (2 hours)
          </button>
          <form
            className="join-by-id"
            onSubmit={(e) => {
              e.preventDefault();
              if (joinId.trim()) openRoom(joinId.trim());
            }}
          >
            <input
              value={joinId}
              onChange={(e) => setJoinId(e.target.value)}
              placeholder="Room id from a link"
              aria-label="Room id"
            />
            <button className="ghost" type="submit">
              Open
            </button>
          </form>
        </section>
        {albumPage ? (
          <section className="glass card">
            <div className="section-head">
              <h2>{albumPage.collection.title}</h2>
              <button className="ghost" onClick={() => setAlbumPage(null)}>Back</button>
            </div>
            <p className="muted small">
              {albumPage.collection.artist || ""} · {albumPage.tracks.length} tracks · Deezer
            </p>
            <button
              className="primary wide"
              disabled={!auth || albumPage.tracks.length === 0}
              onClick={() =>
                playFromHome(albumPage.tracks.map((t) => queueQuery(t.artist, t.title)))
              }
            >
              <Play size={17} /> Play all in a new room
            </button>
            <div className="stack">
              {albumPage.tracks.map((t, i) => (
                <button
                  key={t.id}
                  className="list-row"
                  disabled={!auth}
                  onClick={() => playFromHome([queueQuery(t.artist, t.title)])}
                >
                  <span className="muted small">{i + 1}</span>
                  <span className="grow truncate">{t.title}</span>
                  <span className="muted small">{t.artist || ""}</span>
                </button>
              ))}
            </div>
          </section>
        ) : (
          <>
            {api && <ChatPanel chat={api.chat} />}
            {favorites.length > 0 && (
              <section className="glass card">
                <h2>Favorites</h2>
                <div className="chip-row">
                  {favorites.map((t) => (
                    <button key={t.id} className="chip" disabled={!auth}
                      onClick={() => playFromHome([queueQuery(t.artist, t.title)])}>
                      <Heart size={13} /> {t.title}
                    </button>
                  ))}
                </div>
              </section>
            )}
            {recent.length > 0 && (
              <section className="glass card">
                <h2>Recently played</h2>
                <div className="chip-row">
                  {recent.map((t) => (
                    <button key={t.id} className="chip" disabled={!auth}
                      onClick={() => playFromHome([queueQuery(t.artist, t.title)])}>
                      {t.title}
                    </button>
                  ))}
                </div>
              </section>
            )}
            {discovery && (
              <section className="glass card">
                <h2>Trending</h2>
                <div className="stack">
                  {discovery.trending.slice(0, 8).map((t, i) => (
                    <button key={t.id} className="list-row" disabled={!auth}
                      onClick={() => playFromHome([queueQuery(t.artist, t.title)])}>
                      <span className="muted small">{i + 1}</span>
                      {t.thumbnail && <img src={t.thumbnail} alt="" className="avatar-img" />}
                      <span className="grow truncate">{t.title}</span>
                      <span className="muted small">{t.artist || ""}</span>
                    </button>
                  ))}
                </div>
                <div className="section-head"><h2>Latest albums</h2></div>
                <div className="chip-row">
                  {discovery.latest.map((c) => (
                    <button key={c.id} className="chip" disabled={!auth} onClick={() => openCollection(c)}>
                      {c.title}{c.artist ? ` — ${c.artist}` : ""}
                    </button>
                  ))}
                </div>
                <div className="section-head"><h2>Top albums</h2></div>
                <div className="chip-row">
                  {discovery.albums.map((c) => (
                    <button key={c.id} className="chip" disabled={!auth} onClick={() => openCollection(c)}>
                      {c.title}{c.artist ? ` — ${c.artist}` : ""}
                    </button>
                  ))}
                </div>
                <div className="section-head"><h2>Artists</h2></div>
                <div className="chip-row">
                  {discovery.artists.map((c) => (
                    <button key={c.id} className="chip" disabled={!auth} onClick={() => openCollection(c)}>
                      {c.title}
                    </button>
                  ))}
                </div>
              </section>
            )}
            {genres.length > 0 && (
              <section className="glass card">
                <h2>Genres</h2>
                <div className="chip-row">
                  {genres.map((genre) => (
                    <button key={genre.id}
                      className={genreName === genre.name ? "chip chip-on" : "chip"}
                      disabled={!auth} onClick={() => openGenre(genre)}>
                      {genre.name}
                    </button>
                  ))}
                </div>
                {genreTracks.length > 0 && (
                  <>
                    <div className="section-head"><h2>{genreName}</h2></div>
                    <div className="stack">
                      {genreTracks.slice(0, 10).map((t, i) => (
                        <button key={t.id} className="list-row" disabled={!auth}
                          onClick={() => playFromHome([queueQuery(t.artist, t.title)])}>
                          <span className="muted small">{i + 1}</span>
                          <span className="grow truncate">{t.title}</span>
                          <span className="muted small">{t.artist || ""}</span>
                        </button>
                      ))}
                    </div>
                  </>
                )}
              </section>
            )}
          </>
        )}
      </main>
    );
  }

  // --- Join gate ---
  if (!snapshot) {
    return (
      <main className="shell center">
        <section className="glass card gate">
          <Radio className="accent" size={40} />
          <h1>Parlay Room</h1>
          <p className="muted">
            {connection === "connecting"
              ? "Authenticating and loading the room…"
              : error || "Room access is required."}
          </p>
          {connection === "connecting" && <LoaderCircle className="spin" />}
          {connection !== "connecting" &&
            (reentryRequired || reentryPending ? (
              <div className="stack">
                <p className="warn-text">
                  {reentryPending
                    ? "Your re-entry request is pending owner approval."
                    : "The owner must approve your re-entry."}
                </p>
                <button
                  className="primary wide"
                  disabled={reentryPending}
                  onClick={requestReentry}
                >
                  {reentryPending ? "Request pending" : "Request re-entry"}
                </button>
              </div>
            ) : (
              <form className="stack" onSubmit={join}>
                <input
                  type="password"
                  placeholder="Room password, if required"
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                />
                <button className="primary wide" type="submit">
                  Join room
                </button>
              </form>
            ))}
          <button
            className="ghost wide"
            onClick={() => {
              setRoomId("");
              setConnection("online");
              void loadRooms();
            }}
          >
            Back to your rooms
          </button>
          <p className="muted small">
            Room links identify a room. The backend still decides admission and permissions.
          </p>
        </section>
      </main>
    );
  }

  // --- Room: 2D liquid-glass player primary ---
  const position = authoritativePosition(snapshot.playback);
  const duration = snapshot.playback.track?.duration || 0;
  const progress = duration > 0 ? Math.min(100, (position / duration) * 100) : 0;
  return (
    <main className="shell">
      <header className="topbar">
        <div>
          <div className="title-row">
            <h1>Parlay Room</h1>
            <span className={`badge ${connection === "online" ? "badge-live" : "badge-warn"}`}>
              {connection}
            </span>
            {snapshot.state === "recovering" && <span className="badge badge-warn">recovering</span>}
          </div>
          <p className="muted small">
            {snapshot.kind === "group"
              ? "Telegram group voice chat"
              : snapshot.expires_at
                ? `Expires ${new Date(snapshot.expires_at * 1000).toLocaleString()}`
                : "Personal room"}
          </p>
        </div>
        <div className="row">
          <button
            className="icon-btn"
            aria-label="Toggle reduced graphics"
            title="Toggle reduced graphics"
            onClick={() => setReduced((v) => !v)}
          >
            {reduced ? <Check size={18} /> : <RefreshCw size={18} />}
          </button>
          <button
            className={`icon-btn ${show3d ? "icon-btn-on" : ""}`}
            aria-label="Toggle 3D room view"
            title="3D room view"
            onClick={() => setShow3d((v) => !v)}
          >
            <Box size={18} />
          </button>
        </div>
      </header>

      {connection !== "online" && (
        <div className="banner banner-warn">
          <WifiOff size={17} /> Shared controls are disabled. Reconnecting and fetching a
          fresh snapshot.
        </div>
      )}
      {error && <ErrorBanner error={error} clear={() => setError("")} />}

      {show3d && (
        <section className="glass scene-card">
          <Suspense fallback={<div className="yt-empty">Preparing room…</div>}>
            <RoomScene
              members={snapshot.members}
              ownId={ownId}
              presence={presence}
              theme={snapshot.settings.theme}
              reduced={reduced}
              onMove={sendMove}
            />
          </Suspense>
          <div className="scene-hint">Tap floor or use WASD / arrow keys to move</div>
        </section>
      )}

      <section className="glass player-card">
        <div
          className={
            snapshot.settings.tv_size === "large"
              ? "player-stage stage-large"
              : snapshot.settings.tv_size === "small"
                ? "player-stage stage-small"
                : "player-stage"
          }
        >
          {snapshot.kind === "group" ? (
            <div className="yt-empty">
              <div>
                <p className="yt-empty-title">
                  {snapshot.playback.track?.title || "Nothing playing in the voice chat"}
                </p>
                <p className="muted small">
                  Group rooms play in the Telegram voice chat — controls here drive the
                  same playback.
                </p>
              </div>
            </div>
          ) : (
            <YouTubePlayerView playback={snapshot.playback} />
          )}
        </div>
        <div className="now-playing">
          <div className="np-main">
            <p className="np-title">{snapshot.playback.track?.title || "Nothing playing"}</p>
            <p className="muted small">
              {formatTime(position)}
              {duration > 0 ? ` / ${formatTime(duration)}` : ""} · {snapshot.playback.status}
            </p>
            <div className="progress">
              <div className="progress-fill" style={{ width: `${progress}%` }} />
            </div>
          </div>
          {snapshot.playback.track && (<>
          <button
            className="control-btn"
            disabled={disabled || !snapshot.permissions.control}
            onClick={() => act(snapshot.playback.status === "playing" ? "pause" : "resume")}
            aria-label={snapshot.playback.status === "playing" ? "Pause room" : "Resume room"}
          >
            {snapshot.playback.status === "playing" ? <Pause /> : <Play />}
          </button>
          <button
            className="control-btn control-primary"
            disabled={disabled || !snapshot.permissions.control}
            onClick={() => act("skip")}
            aria-label="Skip track"
          >
            <SkipForward />
          </button>
          </>)}
        </div>
        <div className="chip-row pad-x">
          {snapshot.playback.track && (
            <button
              className={favorites.some((f) => f.id === snapshot.playback.track?.id) ? "chip chip-on" : "chip"}
              onClick={() => {
                const t = snapshot.playback.track;
                if (t)
                  toggleFavorite({
                    id: t.id, title: t.title, artist: t.artist,
                    thumbnail: t.thumbnail, source_url: t.source_url,
                    youtube_id: t.youtube_id, duration: t.duration,
                    source: "room", at: 0,
                  });
              }}
            >
              <Heart size={13} /> Favorite
            </button>
          )}
          <span className="chip"><Moon size={13} /> Sleep</span>
          {[15, 30, 60].map((m) => (
            <button key={m} className="chip" disabled={disabled} onClick={() => setSleep(m)}>
              {m}m
            </button>
          ))}
          {sleepDeadline && (
            <button className="chip chip-on" onClick={() => setSleep(0)}>
              Pauses {new Date(sleepDeadline * 1000).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })} — cancel
            </button>
          )}
        </div>
        <p className="muted small pad-x">
          Local volume affects this device only. Mute it when you also hear the Telegram
          voice chat to avoid double audio.
        </p>
      </section>

      <section className="glass card panels">
        <nav className="panel-tabs">
          {(
            [
              ["queue", Search, "Queue"],
              ["people", Users, "People"],
              ["picks", Sparkles, "ML picks"],
              ["library", Library, "Library"],
              ["settings", Settings, "Settings"],
            ] as const
          ).map(([key, Icon, label]) => (
            <button
              key={key}
              className={panel === key ? "tab tab-on" : "tab"}
              onClick={() => (key === "picks" ? loadPicks() : setPanel(key))}
              aria-label={label}
            >
              <Icon size={19} />
              <span>{label}</span>
            </button>
          ))}
        </nav>
        <div className="panel-body">
          {panel === "queue" && (
            <QueuePanel
              snapshot={snapshot}
              query={query}
              setQuery={setQuery}
              results={results}
              search={search}
              disabled={disabled}
              act={act}
            />
          )}
          {panel === "library" && (
            <LibraryPanel
              favorites={favorites}
              recent={recent}
              discovery={discovery}
              disabled={disabled || !snapshot.permissions.queue}
              queue={(q) => act("queue_add", { query: q })}
              toggleFavorite={toggleFavorite}
            />
          )}
          {panel === "people" && (
            <PeoplePanel snapshot={snapshot} ownId={ownId} disabled={disabled} act={act} />
          )}
          {panel === "settings" && (
            <SettingsPanel snapshot={snapshot} disabled={disabled} act={act} />
          )}
          {panel === "picks" && (
            <PicksPanel
              picks={picks}
              status={picksStatus}
              enabled={compassEnabled}
              setEnabled={setCompassEnabled}
              quiet={quiet}
              setQuiet={setQuiet}
              disabled={disabled}
              save={async () => {
                if (!api) return;
                try {
                  await api.compassPreferences({
                    enabled: compassEnabled,
                    count: quiet.count,
                    quiet_start: quietHour(quiet.start),
                    quiet_end: quietHour(quiet.end),
                    timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
                  });
                } catch (e) {
                  setError(errorText(e));
                }
              }}
              feedback={(track, positive) =>
                api?.compassFeedback(track.id, positive, crypto.randomUUID()).catch((e) =>
                  setError(errorText(e)),
                )
              }
              add={(track) => act("queue_add", { query: trackQuery(track) })}
              reset={() => api?.compassReset().catch((e) => setError(errorText(e)))}
              remove={() => api?.compassDelete().catch((e) => setError(errorText(e)))}
            />
          )}
        </div>
      </section>

      <div className="footer-actions">
        <button className="ghost" disabled={disabled} onClick={() => act("leave")}>
          <LogOut size={17} /> Leave
        </button>
        {snapshot.permissions.close && (
          <button className="danger" disabled={disabled} onClick={() => act("close")}>
            Close room
          </button>
        )}
      </div>
    </main>
  );
}

function cleanError(error: string): string {
  if (/403|engine_unavailable|voice bind|open stream/i.test(error))
    return "That song could not start. Try again, or pick another song.";
  if (/timed out|deadline/i.test(error)) return "That took too long. Try again.";
  if (/not configured/i.test(error)) return "That is not set up yet.";
  return error.length > 120 ? "Something went wrong. Try again." : error;
}
function ErrorBanner({ error, clear }: { error: string; clear(): void }) {
  return (
    <div className="banner banner-error">
      <span>{cleanError(error)}</span>
      <button aria-label="Dismiss error" onClick={clear}>
        <X size={17} />
      </button>
    </div>
  );
}

type Act = (action: string, payload?: Record<string, unknown>) => void;

function QueuePanel({
  snapshot,
  query,
  setQuery,
  results,
  search,
  disabled,
  act,
}: {
  snapshot: Snapshot;
  query: string;
  setQuery(v: string): void;
  results: Track[];
  search(e: FormEvent): void;
  disabled: boolean;
  act: Act;
}) {
  return (
    <div>
      <h2>Find music</h2>
      <form className="search-row" onSubmit={search}>
        <input
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder="Song or URL"
        />
        <button className="primary" aria-label="Search">
          <Search size={18} />
        </button>
      </form>
      {results.length > 0 && (
        <div className="chip-row">
          {results.map((track) => (
            <button
              key={track.id}
              className="chip"
              disabled={disabled || !snapshot.permissions.queue}
              onClick={() => act("queue_add", { query: trackQuery(track) })}
            >
              + {track.title}
            </button>
          ))}
        </div>
      )}
      <div className="section-head">
        <h2>Up next</h2>
        <span className="muted small">{snapshot.playback.queue.length}</span>
      </div>
      <div className="stack">
        {snapshot.playback.queue.map((track, i) => (
          <div key={`${track.id}-${i}`} className="list-row">
            <span className="muted small">{i + 1}</span>
            <p className="truncate">{track.title}</p>
          </div>
        ))}
        {!snapshot.playback.queue.length && <p className="muted center-text">The queue is empty.</p>}
      </div>
      {snapshot.permissions.queue && (
        <button
          className="ghost wide"
          disabled={disabled || !query.trim()}
          onClick={() => act("force_play", { query })}
        >
          Play search now
        </button>
      )}
    </div>
  );
}

function PeoplePanel({
  snapshot,
  ownId,
  disabled,
  act,
}: {
  snapshot: Snapshot;
  ownId: string;
  disabled: boolean;
  act: Act;
}) {
  const me = snapshot.members.find((m) => String(m.user_id) === ownId);
  return (
    <div>
      <h2>
        People · {snapshot.members.length}/{snapshot.settings.capacity}
      </h2>
      <div className="stack">
        {snapshot.members.map((member) => (
          <div key={member.user_id} className="list-row">
            {member.photo_url ? (
              <img src={member.photo_url} alt="" className="avatar-img" />
            ) : (
              <div className="avatar-fallback">
                <UserRound size={20} />
              </div>
            )}
            <div className="grow">
              <p className="truncate">
                {/^\d+$/.test(member.first_name) ? "Member" : member.first_name}
                {String(member.user_id) === ownId ? " (you)" : ""}
              </p>
              <p className="muted small capitalize">
                {member.role === "owner" ? (
                  <Crown size={12} />
                ) : member.role === "moderator" ? (
                  <Shield size={12} />
                ) : null}{" "}
                {member.role}
              </p>
            </div>
            {snapshot.permissions.moderate &&
              member.role !== "owner" &&
              String(member.user_id) !== ownId && (
                <div className="row">
                  <button
                    className="icon-btn"
                    disabled={disabled}
                    title="Toggle moderator"
                    onClick={() =>
                      act("moderator", {
                        user_id: Number(member.user_id),
                        enabled: member.role !== "moderator",
                      })
                    }
                  >
                    <Shield size={15} />
                  </button>
                  <button
                    className="icon-btn danger-icon"
                    disabled={disabled}
                    title="Remove member"
                    onClick={() => act("kick", { user_id: Number(member.user_id) })}
                  >
                    <X size={15} />
                  </button>
                </div>
              )}
          </div>
        ))}
      </div>
      {snapshot.pending_reentry.length > 0 && (
        <div>
          <h3>Re-entry requests</h3>
          {snapshot.pending_reentry.map((id) => (
            <button
              key={id}
              className="list-row wide warn-row"
              disabled={disabled || ownId !== String(snapshot.owner_id)}
              onClick={() => act("approve_reentry", { user_id: Number(id) })}
            >
              <span>Re-entry request</span>
              <span>Approve</span>
            </button>
          ))}
        </div>
      )}
      <h3>Your look</h3>
      <p className="muted small">Avatar</p>
      <div className="chip-row">
        {avatars.map((value) => (
          <button
            key={value}
            className={me?.avatar === value ? "chip chip-on" : "chip"}
            disabled={disabled}
            onClick={() => act("appearance", { avatar: value })}
          >
            {value}
          </button>
        ))}
      </div>
      <p className="muted small">Outfit</p>
      <div className="chip-row">
        {outfits.map((value) => (
          <button
            key={value}
            className={me?.outfit === value ? "chip chip-on" : "chip"}
            disabled={disabled}
            onClick={() => act("appearance", { outfit: value })}
          >
            {value}
          </button>
        ))}
      </div>
    </div>
  );
}

function SettingsPanel({
  snapshot,
  disabled,
  act,
}: {
  snapshot: Snapshot;
  disabled: boolean;
  act: Act;
}) {
  const [form, setForm] = useState({
    capacity: snapshot.settings.capacity,
    password: "",
    owner_lock: snapshot.settings.owner_lock,
    queue_all: snapshot.settings.queue_all,
    theme: snapshot.settings.theme,
    tv_size: snapshot.settings.tv_size,
    duration: snapshot.kind === "personal" ? 7200 : 0,
  });
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        const payload: Record<string, unknown> = { ...form };
        if (snapshot.kind !== "personal") {
          delete payload.duration;
          delete payload.password;
        }
        act("settings", payload);
      }}
    >
      <h2>Room settings</h2>
      <label className="field-label">Capacity: {form.capacity}</label>
      <input
        type="range"
        min="2"
        max="15"
        value={form.capacity}
        onChange={(e) => setForm({ ...form, capacity: Number(e.target.value) })}
      />
      {snapshot.kind === "personal" && (
        <>
          <label className="field-label">
            New password (leave blank to disable password protection)
          </label>
          <input
            type="password"
            value={form.password}
            onChange={(e) => setForm({ ...form, password: e.target.value })}
            placeholder={snapshot.settings.password_required ? "Password is enabled" : "No password"}
          />
        </>
      )}
      {(
        [
          ["owner_lock", "Owner lock"],
          ["queue_all", "Everyone can add to queue"],
        ] as const
      ).map(([key, label]) => (
        <label key={key} className="toggle-row">
          <span>{label}</span>
          <input
            type="checkbox"
            checked={form[key]}
            onChange={(e) => setForm({ ...form, [key]: e.target.checked })}
          />
        </label>
      ))}
      <label className="field-label">Theme</label>
      <select value={form.theme} onChange={(e) => setForm({ ...form, theme: e.target.value })}>
        {themes.map((v) => (
          <option key={v}>{v}</option>
        ))}
      </select>
      <label className="field-label">TV size</label>
      <select value={form.tv_size} onChange={(e) => setForm({ ...form, tv_size: e.target.value })}>
        <option value="small">small</option>
        <option value="medium">medium</option>
        <option value="large">large</option>
      </select>
      {snapshot.kind === "personal" && (
        <>
          <label className="field-label">
            Lifetime: {Math.round(form.duration / 60)} minutes
          </label>
          <input
            type="range"
            min="300"
            max="86400"
            step="300"
            value={form.duration}
            onChange={(e) => setForm({ ...form, duration: Number(e.target.value) })}
          />
          <div className="note">
            Lifetime is measured from room creation. The saved expiry shown by the room is
            authoritative.
          </div>
        </>
      )}
      <button
        className="primary wide"
        disabled={disabled || !snapshot.permissions.manage_settings}
      >
        Save settings
      </button>
      {!snapshot.permissions.manage_settings && (
        <p className="muted small">Owner Lock or group authority limits shared settings.</p>
      )}
    </form>
  );
}

function PicksPanel({
  picks,
  status,
  enabled,
  setEnabled,
  quiet,
  setQuiet,
  disabled,
  save,
  feedback,
  add,
  reset,
  remove,
}: {
  picks: Track[];
  status: string;
  enabled: boolean;
  setEnabled(v: boolean): void;
  quiet: { start: string; end: string; count: number };
  setQuiet(v: { start: string; end: string; count: number }): void;
  disabled: boolean;
  save(): Promise<void>;
  feedback(t: Track, p: boolean): unknown;
  add(t: Track): void;
  reset(): unknown;
  remove(): unknown;
}) {
  return (
    <div>
      <div className="row">
        <Compass className="accent" />
        <div>
          <h2>ML picks</h2>
          <p className="muted small">
            {status === "not_configured"
              ? "Recommendations are not configured yet — this panel is wired to /api/ml/picks and will fill in when Compass/ML lands."
              : "Opt in to personal recommendations and control when they appear."}
          </p>
        </div>
      </div>
      <label className="toggle-row">
        <span>Enable recommendations</span>
        <input
          type="checkbox"
          checked={enabled}
          onChange={(e) => setEnabled(e.target.checked)}
        />
      </label>
      <div className="grid-2">
        <label className="field-label">
          Quiet from
          <input
            type="time"
            value={quiet.start}
            onChange={(e) => setQuiet({ ...quiet, start: e.target.value })}
          />
        </label>
        <label className="field-label">
          Quiet until
          <input
            type="time"
            value={quiet.end}
            onChange={(e) => setQuiet({ ...quiet, end: e.target.value })}
          />
        </label>
      </div>
      <label className="field-label">Recommendation count: {quiet.count}</label>
      <input
        type="range"
        min="1"
        max="10"
        value={quiet.count}
        onChange={(e) => setQuiet({ ...quiet, count: Number(e.target.value) })}
      />
      <button className="primary wide" onClick={() => save()}>
        Save preference
      </button>
      <div className="stack">
        {picks.map((track) => (
          <div key={track.id} className="list-row">
            <p className="truncate grow">{track.title}</p>
            <button className="icon-btn" aria-label="Good recommendation" onClick={() => feedback(track, true)}>
              <Heart size={15} />
            </button>
            <button className="icon-btn" aria-label="Poor recommendation" onClick={() => feedback(track, false)}>
              <ThumbsDown size={15} />
            </button>
            <button className="chip" disabled={disabled} onClick={() => add(track)}>
              Queue <ChevronRight size={14} />
            </button>
          </div>
        ))}
        {picks.length === 0 && status !== "not_configured" && (
          <p className="muted center-text">No picks yet — play a few tracks first.</p>
        )}
      </div>
      <div className="grid-2">
        <button className="ghost" onClick={() => reset()}>
          Reset signals
        </button>
        <button className="danger" onClick={() => remove()}>
          Delete data
        </button>
      </div>
    </div>
  );
}

function LibraryPanel({
  favorites,
  recent,
  discovery,
  disabled,
  queue,
  toggleFavorite,
}: {
  favorites: LibraryTrack[];
  recent: LibraryTrack[];
  discovery: Discovery | null;
  disabled: boolean;
  queue(query: string): void;
  toggleFavorite(track: LibraryTrack): void;
}) {
  const q = (artist: string | undefined, title: string) =>
    artist ? `${artist} - ${title}` : title;
  const row = (t: LibraryTrack, fav: boolean) => (
    <div key={t.id} className="list-row">
      <button className="grow truncate" disabled={disabled} onClick={() => queue(q(t.artist, t.title))}>
        + {t.title}
        {t.artist ? <span className="muted small"> — {t.artist}</span> : null}
      </button>
      <button
        className={fav ? "icon-btn icon-btn-on" : "icon-btn"}
        aria-label={fav ? "Remove favorite" : "Add favorite"}
        onClick={() => toggleFavorite(t)}
      >
        <Heart size={16} />
      </button>
    </div>
  );
  return (
    <div>
      <h2>Favorites</h2>
      <div className="stack">
        {favorites.map((t) => row(t, true))}
        {!favorites.length && <p className="muted center-text">No favorites yet. Tap Favorite on the playing track.</p>}
      </div>
      <div className="section-head"><h2>Recently played</h2></div>
      <div className="stack">
        {recent.map((t) => row(t, favorites.some((f) => f.id === t.id)))}
        {!recent.length && <p className="muted center-text">Nothing played yet.</p>}
      </div>
      {discovery && discovery.trending.length > 0 && (
        <>
          <div className="section-head"><h2>Trending</h2></div>
          <div className="stack">
            {discovery.trending.slice(0, 10).map((t) =>
              row(
                {
                  id: `deezer:${t.id}`,
                  title: t.title,
                  artist: t.artist,
                  thumbnail: t.thumbnail,
                  source_url: t.url,
                  duration: t.duration_sec,
                  source: "deezer",
                  at: 0,
                },
                favorites.some((f) => f.id === `deezer:${t.id}`),
              ),
            )}
          </div>
        </>
      )}
    </div>
  );
}
