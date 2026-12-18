// Telegram listening rooms. Shared playback state belongs to the server;
// the optional browser player and 3D scene are local views of that state.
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
  ArrowLeft,
  AudioLines,
  Box,
  Check,
  ChevronRight,
  Compass,
  Copy,
  Crown,
  Heart,
  Library,
  Moon,
  Music2,
  LoaderCircle,
  ListMusic,
  LogOut,
  Pause,
  Play,
  Plus,
  Radio,
  SearchX,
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
import { acceptSnapshot, roomFrame } from "./lib/roomState";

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
}

export default function App() {
  const [auth, setAuth] = useState<Auth | null>(null);
  const token = useRef("");
  const [roomId, setRoomId] = useState("");
  const [homeTab, setHomeTab] = useState<"rooms" | "discover" | "library">("rooms");
  const [roomRequest, setRoomRequest] = useState<"loading" | "done" | "error">("loading");
  const [discoveryRequest, setDiscoveryRequest] = useState<"loading" | "done" | "error">("loading");
  const [restartConnection, setRestartConnection] = useState(0);
  const [pending, setPending] = useState(false);
  const [roomActionPending, setRoomActionPending] = useState(false);
  const selectedRoom = useRef("");
  const selection = useRef(0);
  const authRequest = useRef<Promise<Auth> | null>(null);
  const activeAction = useRef<symbol | null>(null);
  const [rooms, setRooms] = useState<Snapshot[]>([]);
  const [snapshot, setSnapshot] = useState<Snapshot | null>(null);
  const [presence, setPresence] = useState<Presence[]>([]);
  const [connection, setConnection] = useState<ConnectionState>("connecting");
  const [error, setError] = useState("");
  const [password, setPassword] = useState("");
  const [joinId, setJoinId] = useState("");
  const [reentryRequired, setReentryRequired] = useState(false);
  const [canJoin, setCanJoin] = useState(false);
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
  const [queueVersion, bumpQueue] = useState(0);
  const drainingQueue = useRef(false);
  const pendingQueue = useRef<{ id: string; queries: string[] } | null>(null);
  const lastRecentId = useRef("");
  const [query, setQuery] = useState("");
  const [results, setResults] = useState<Track[]>([]);
  const [searchState, setSearchState] = useState<"idle" | "loading" | "done" | "error">("idle");
  const searchRequest = useRef(0);
  const [showLocal, setShowLocal] = useState(false);
  const [copiedRoom, setCopiedRoom] = useState("");
  const [picks, setPicks] = useState<Track[]>([]);
  const [picksStatus, setPicksStatus] = useState("");
  const [compassEnabled, setCompassEnabled] = useState(false);
  const [quiet, setQuiet] = useState({ start: "22:00", end: "08:00", count: 5 });
  const [reduced, setReduced] = useState(false);
  const [show3d, setShow3d] = useState(false);
  const [, setTick] = useState(0);
  const socket = useRef<WebSocket | null>(null);
  const moveSent = useRef(0);
  const moveSeq = useRef(0);
  const api = useMemo(() => (token.current ? client(token.current) : null), [auth]);
  const ownId = String(auth?.user.id ?? "");
  const disabled = connection !== "online" || snapshot?.state !== "active" || roomActionPending;
  const canAddFromApp = snapshot?.kind === "personal";

  const freshAuth = useCallback(async () => {
    const initData = window.Telegram?.WebApp.initData || "";
    if (!initData) throw new Error("Open this Mini App from Telegram to authenticate.");
    if (authRequest.current) return authRequest.current;
    const request = authenticate(initData).then((session) => {
      token.current = session.token;
      setAuth(session);
      return session;
    });
    authRequest.current = request;
    try { return await request; }
    finally { if (authRequest.current === request) authRequest.current = null; }
  }, []);

  const loadLibrary = useCallback(async () => {
    if (!token.current) return;
    const activeApi = client(token.current);
    // Each rail/list is best-effort on its own: one failing source
    // must not blank the rest of the home screen.
    setDiscoveryRequest("loading");
    activeApi.discovery().then((data) => {
      setDiscovery(data);
      setDiscoveryRequest("done");
    }).catch(() => setDiscoveryRequest("error"));
    activeApi.favorites().then((o) => setFavorites(o.favorites)).catch(() => {});
    activeApi.recent().then((o) => setRecent(o.recent)).catch(() => {});
    activeApi.genres().then((o) => setGenres(o.genres)).catch(() => {});
  }, []);

  const loadRooms = useCallback(async () => {
    if (!token.current) return;
    setRoomRequest("loading");
    try {
      setRooms((await client(token.current).rooms()).rooms);
      setRoomRequest("done");
    } catch {
      setRoomRequest("error");
    }
  }, []);

  useEffect(() => {
    const telegram = window.Telegram?.WebApp;
    telegram?.ready();
    telegram?.expand();
    applyTelegramTheme();
    telegram?.onEvent?.("themeChanged", applyTelegramTheme);
    setReduced(
      window.matchMedia("(prefers-reduced-motion: reduce)").matches ||
        (navigator.hardwareConcurrency || 8) <= 4,
    );
    let active = true;
    freshAuth()
      .then((session) => {
        if (!active) return;
        const candidate = roomCandidate(session.start_param);
        selectedRoom.current = candidate;
        selection.current++;
        setRoomId(candidate);
        if (!candidate) {
          setConnection("online");
          void loadRooms();
        }
        void loadLibrary();
      })
      .catch((e) => {
        if (!active) return;
        setError(errorText(e));
        setConnection("offline");
      });
    return () => {
      active = false;
      telegram?.offEvent?.("themeChanged", applyTelegramTheme);
    };
  }, [freshAuth, loadRooms, loadLibrary]);

  // The progress bar is the only periodic UI tick; room state is socket-driven.
  useEffect(() => {
    if (!roomId) return;
    const id = window.setInterval(() => setTick((v) => v + 1), 1000);
    return () => window.clearInterval(id);
  }, [roomId]);

  useEffect(() => {
    if (!roomId || !token.current) return;
    const id = roomId;
    const epoch = selection.current;
    let disposed = false;
    let retryTimer: number | undefined;
    let activeSocket: WebSocket | null = null;
    let failures = 0;
    let reauthed = false;
    const current = () => !disposed && selection.current === epoch && selectedRoom.current === id;
    const receive = (next: Snapshot) =>
      setSnapshot((old) => current() ? acceptSnapshot(id, old, next) : old);
    const retry = () => {
      if (!current()) return;
      failures++;
      if (failures > 5) {
        setConnection("offline");
        setCanJoin(false);
        setError("Could not reconnect to the room. Reconnect to try again.");
        return;
      }
      setConnection("reconnecting");
      retryTimer = window.setTimeout(() => void connect(), Math.min(1500 * 2 ** (failures - 1), 15000));
    };
    const connect = async () => {
      try {
        const api = client(token.current);
        const next = await api.snapshot(id);
        if (!current()) return;
        receive(next);
        const { ticket } = await api.ticket(id);
        if (!current()) return;
        const ws = new WebSocket(websocketUrl(id, ticket));
        activeSocket = ws;
        socket.current = ws;
        ws.onopen = () => {
          if (!current() || activeSocket !== ws) return;
          failures = 0;
          setConnection("online");
        };
        ws.onmessage = (event) => {
          if (!current() || activeSocket !== ws) return;
          const frame = roomFrame(event.data);
          if (frame?.type === "snapshot") receive(frame.snapshot);
          if (frame?.type === "presence") setPresence(frame.players);
        };
        ws.onclose = (event) => {
          if (!current() || activeSocket !== ws) return;
          activeSocket = null;
          if (socket.current === ws) socket.current = null;
          setPresence([]);
          if (event?.code === 1008) setSnapshot(null); // access or session revoked
          retry();
        };
        ws.onerror = () => ws.close();
      } catch (e) {
        if (!current()) return;
        if (e instanceof ApiError) {
          if (e.status === 401 && !reauthed) {
            reauthed = true;
            try {
              await freshAuth();
              if (current()) void connect();
              return;
            } catch {
              if (!current()) return;
            }
          }
          if (e.status === 403 || e.status === 404 || e.status === 410)
            setSnapshot(null);
          setCanJoin(e.status === 403 && e.code === "not_admitted");
          if (e.status === 403 && e.code === "reentry_required") {
            setReentryRequired(true);
            setError("");
          } else if (e.status === 401 || e.status === 403 || e.status === 404 || e.status === 410) {
            setError(e.status === 401 ? "Telegram sign-in expired. Close and reopen Parlay." :
              e.code === "not_admitted" ? "" : errorText(e));
          } else if (e.status >= 500) {
            retry();
            return;
          } else setError(errorText(e));
          setConnection("offline");
        } else retry();
      }
    };
    void connect();
    return () => {
      disposed = true;
      window.clearTimeout(retryTimer);
      if (socket.current === activeSocket) socket.current = null;
      activeSocket?.close();
    };
  }, [roomId, restartConnection, freshAuth]);

  const openRoom = (id: string) => {
    if (id === selectedRoom.current) return;
    selectedRoom.current = id;
    selection.current++;
    searchRequest.current++;
    activeAction.current = null;
    setRoomActionPending(false);
    setSnapshot(null);
    setPresence([]);
    setQuery("");
    setResults([]);
    setSearchState("idle");
    setPassword("");
    setSleepDeadline(null);
    setReentryRequired(false);
    setCanJoin(false);
    setReentryPending(false);
    setShow3d(false);
    setShowLocal(false);
    setCopiedRoom("");
    setPanel("queue");
    setError("");
    setConnection(id ? "connecting" : "online");
    setRoomId(id);
    if (!id) {
      setHomeTab("rooms");
      void loadRooms();
    }
  };

  const createRoom = async (queries: string[] = []) => {
    if (!api || pending) return;
    setPending(true);
    setError("");
    try {
      const created = await api.createRoom(7200);
      pendingQueue.current = queries.length ? { id: created.id, queries } : null;
      openRoom(created.id);
    } catch (e) {
      setError(errorText(e));
    } finally {
      setPending(false);
    }
  };

  const join = async (event: FormEvent) => {
    event.preventDefault();
    if (!api || !roomId || pending) return;
    const epoch = selection.current;
    setPending(true);
    try {
      setReentryRequired(false);
      setError("");
      const joined = await api.join(roomId, password || undefined);
      if (selection.current !== epoch) return;
      setPassword("");
      setSnapshot((old) => acceptSnapshot(roomId, old, joined));
      setConnection("connecting");
      setRestartConnection((v) => v + 1);
    } catch (e) {
      if (selection.current !== epoch) return;
      if (e instanceof ApiError && e.status === 403 && e.code === "reentry_required") {
        setReentryRequired(true);
        setError("");
      } else setError(errorText(e));
    } finally { setPending(false); }
  };

  const requestReentry = async () => {
    if (!api || !roomId || reentryPending || pending) return;
    const epoch = selection.current;
    setPending(true);
    try {
      setError("");
      const result = await api.requestReentry(roomId);
      if (selection.current === epoch && result.status === "pending") {
        setReentryPending(true);
        setReentryRequired(false);
      }
    } catch (e) {
      if (selection.current === epoch) setError(errorText(e));
    } finally { setPending(false); }
  };

  const act = async (action: string, payload: Record<string, unknown> = {}): Promise<boolean> => {
    if (!api || !snapshot || connection !== "online" || activeAction.current) return false;
    if (!canAddFromApp && (action === "queue_add" || action === "force_play")) return false;
    const epoch = selection.current;
    const marker = Symbol(action);
    activeAction.current = marker;
    setRoomActionPending(true);
    const current = () => selection.current === epoch && selectedRoom.current === roomId;
    const receive = (next: Snapshot) => setSnapshot((old) => current() ? acceptSnapshot(roomId, old, next) : old);
    try {
      setError("");
      const next = await api.action(roomId, snapshot.revision, action, payload);
      if (!current()) return false;
      if (action === "leave" || action === "close") openRoom("");
      else receive(next);
      return true;
    } catch (e) {
      if (!current()) return false;
      if (e instanceof ApiError && e.status === 409) {
        setError("The room changed. Review the latest queue and try again.");
        if (e.snapshot) receive(e.snapshot);
        else
          try { receive(await api.snapshot(roomId)); } catch { /* socket will resync */ }
      } else if (e instanceof ApiError && e.status === 401) {
        setConnection("connecting");
        setRestartConnection((v) => v + 1);
        setError("Session expired. Reconnecting before accepting more controls.");
      } else if (e instanceof ApiError && e.code === "unsupported_source") {
        setError("This source cannot be played in a Telegram voice chat.");
      } else setError(errorText(e));
      return false;
    } finally {
      if (activeAction.current === marker) {
        activeAction.current = null;
        setRoomActionPending(false);
      }
    }
  };

  const search = async (event: FormEvent) => {
    event.preventDefault();
    if (!api || !canAddFromApp || !query.trim()) return;
    const request = ++searchRequest.current;
    setSearchState("loading");
    setResults([]);
    try {
      const { tracks } = await api.search(query.trim());
      if (searchRequest.current !== request) return;
      setResults(tracks);
      setSearchState("done");
    } catch (e) {
      if (searchRequest.current !== request) return;
      setSearchState("error");
      setError(errorText(e));
    }
  };

  const reconnectRoom = () => {
    setError("");
    setConnection("connecting");
    setRestartConnection((v) => v + 1);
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

  const playFromHome = (queries: string[]) => {
    if (queries.length) void createRoom(queries);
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
    const epoch = selection.current;
    try {
      const out = await api.setSleep(roomId, minutes);
      if (selection.current === epoch) setSleepDeadline(out.sleep ? out.sleep.deadline_unix : null);
    } catch (e) {
      if (selection.current === epoch) setError(errorText(e));
    }
  };

  // Queue home picks sequentially with the latest room revision. Leave the
  // remaining list untouched if a request is rejected, rather than silently
  // skipping one and endlessly replaying the rest.
  useEffect(() => {
    const batch = pendingQueue.current;
    if (disabled || activeAction.current || drainingQueue.current || !batch || batch.id !== roomId) return;
    const [next] = batch.queries;
    if (!next) return;
    drainingQueue.current = true;
    void act("queue_add", { query: next }).then((ok) => {
      drainingQueue.current = false;
      if (pendingQueue.current === batch) {
        if (ok && selectedRoom.current === batch.id) batch.queries.shift();
        else pendingQueue.current = null;
      }
      bumpQueue((v) => v + 1);
    });
    // Only attempt again once the mutation has settled and rendered.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [roomId, disabled, snapshot?.revision, queueVersion]);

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
    let active = true;
    api
      .sleep(roomId)
      .then((o) => { if (active) setSleepDeadline(o.sleep ? o.sleep.deadline_unix : null); })
      .catch(() => {});
    return () => { active = false; };
  }, [api, roomId]);

  // --- Home: rooms list (no room selected) ---
  if (!roomId) {
    return (
      <main className="shell home-shell">
        <header className="topbar site-bar">
          <div className="wordmark"><Brand /><h1>Parlay</h1></div>
          <span className="account-chip">
            {auth?.user.photo_url ? <img src={auth.user.photo_url} alt="" /> : <UserRound size={16} />}
            <span>{auth?.user.first_name || "Telegram"}</span>
          </span>
        </header>
        {error && <ErrorBanner error={error} clear={() => setError("")} />}
        <nav className="home-nav" aria-label="Parlay sections">
          {([["rooms", Radio, "Rooms"], ["discover", Compass, "Discover"], ["library", Library, "Library"]] as const)
            .map(([key, Icon, label]) => (
              <button key={key} aria-pressed={homeTab === key} onClick={() => {
                setHomeTab(key);
                setAlbumPage(null);
              }}>
                <Icon size={18} /><span>{label}</span>
              </button>
            ))}
        </nav>
        {homeTab === "rooms" && <>
          <section className="home-hero" aria-labelledby="home-hero-title">
            <div className="hero-copy">
              <span className="eyebrow"><Radio size={15} /> PARLAY ROOMS</span>
              <h2 id="home-hero-title">Get in the room.</h2>
              <p>Start a queue. Bring someone in. Listen together.</p>
              <button className="primary" disabled={!auth || pending} onClick={() => void createRoom()}>
                <Plus size={18} /> {pending ? "Creating…" : "Create a room"}
              </button>
            </div>
            <div className="record-art" aria-hidden="true"><span><AudioLines /></span></div>
          </section>
          <div className="home-rooms">
            <section className="glass card">
              <div className="section-head at-top"><h2>Your rooms</h2><span className="muted small">{rooms.length || ""}</span></div>
              {!auth && <p className="muted">{connection === "offline" ? "Open Parlay from Telegram to sign in." : "Signing in…"}</p>}
              {auth && roomRequest === "loading" && <p className="muted" role="status">Loading your rooms…</p>}
              {auth && roomRequest === "error" && <button className="ghost" onClick={loadRooms}>Retry room list</button>}
              {auth && roomRequest === "done" && rooms.length === 0 && <p className="muted">Your active rooms will appear here.</p>}
              <div className="room-list">
                {rooms.map((room) => (
                  <button key={room.id} className="room-row" onClick={() => openRoom(room.id)}>
                    <TrackArt url={room.playback.track?.thumbnail} />
                    <span className="room-row-main grow">
                      <strong className="truncate">{room.playback.track?.title || "Nothing playing"}</strong>
                      <span className="muted small">
                        {room.kind === "group" ? "Telegram voice chat" : "Personal room"} · {room.members.length} listening
                      </span>
                    </span>
                    <ChevronRight size={18} />
                  </button>
                ))}
              </div>
            </section>
            <section className="glass card join-card">
              <h2>Join a room</h2>
              <p className="muted small">Open its invitation in Telegram, or enter a room ID.</p>
              <form className="join-by-id" onSubmit={(e) => {
                e.preventDefault();
                if (auth && joinId.trim()) openRoom(joinId.trim());
              }}>
                <input value={joinId} onChange={(e) => setJoinId(e.target.value)} placeholder="Room ID" aria-label="Room ID" />
                <button className="ghost" type="submit" disabled={!auth || !joinId.trim()}>Open</button>
              </form>
            </section>
          </div>
        </>}
        {homeTab === "discover" && <><div className="page-heading"><h2>Discover</h2><p className="muted">Find a track, then open a personal room with a YouTube match.</p></div>
        {auth && discoveryRequest === "loading" && <p role="status" className="muted">Loading music…</p>}
        {auth && discoveryRequest === "error" && <button className="ghost" onClick={loadLibrary}>Retry discovery</button>}
        {!auth && <p className="muted">Open Parlay from Telegram to browse.</p>}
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
              <Play size={17} /> Find these tracks in a personal room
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
            {discovery && (
              <section className="glass card">
                <h2>Trending</h2>
                <div className="discovery-grid">
                  {discovery.trending.slice(0, 8).map((t) => (
                    <button className="discovery-tile" key={t.id} disabled={!auth || pending}
                      onClick={() => playFromHome([queueQuery(t.artist, t.title)])}>
                      <TrackArt url={t.thumbnail} /><strong className="truncate">{t.title}</strong>
                      <span className="muted small truncate">{t.artist || "Track"}</span>
                    </button>
                  ))}
                </div>
              </section>
            )}
            {discovery && (
              <section className="glass card">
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
        </>}
        {homeTab === "library" && <><div className="page-heading"><h2>Your library</h2><p className="muted">Favorites and tracks you’ve heard in Parlay.</p></div>
          {!favorites.length && !recent.length && <p className="muted">{auth ? "Save a track in a room to start your library." : "Open Parlay from Telegram to view your library."}</p>}
          {([["Favorites", favorites], ["Recently played", recent]] as const).map(([name, tracks]) => {
            return tracks.length ? <section className="glass card" key={name}>
              <h2>{name}</h2><div className="discovery-grid">{tracks.map((t) => (
                <button className="discovery-tile" key={t.id} disabled={!auth || pending}
                  onClick={() => playFromHome([t.youtube_id ? `https://www.youtube.com/watch?v=${t.youtube_id}` : t.source_url || queueQuery(t.artist, t.title)])}>
                  <TrackArt url={t.thumbnail} /><strong className="truncate">{t.title}</strong>
                  <span className="muted small truncate">{t.artist || "Track"}</span>
                </button>
              ))}</div>
            </section> : null;
          })}
        </>}
      </main>
    );
  }

  // --- Join gate ---
  if (!snapshot) {
    return (
      <main className="shell center gate-shell">
        <section className="glass card gate">
          <Brand />
          <h1>Parlay Room</h1>
          <p className="muted">
            {connection === "connecting"
              ? "Authenticating and loading the room…"
              : error || "Room access is required."}
          </p>
          {connection === "connecting" && <LoaderCircle className="spin" />}
          {connection === "reconnecting" && <p className="muted" role="status">Waiting for the room gateway…</p>}
          {connection === "offline" && auth &&
            (reentryRequired || reentryPending ? (
              <div className="stack">
                <p className="warn-text">
                  {reentryPending
                    ? "Your re-entry request is pending owner approval."
                    : "The owner must approve your re-entry."}
                </p>
                <button
                  className="primary wide"
                  disabled={reentryPending || pending}
                  onClick={requestReentry}
                >
                  {reentryPending ? "Request pending" : "Request re-entry"}
                </button>
              </div>
            ) : canJoin ? (
              <form className="stack" onSubmit={join}>
                <label className="field-label" htmlFor="room-password">Room password</label>
                <input
                  id="room-password"
                  type="password"
                  placeholder="Room password, if required"
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                />
                <button className="primary wide" type="submit" disabled={pending}>
                  {pending ? "Joining…" : "Join room"}
                </button>
              </form>
            ) : <button className="primary wide" onClick={reconnectRoom}>Reconnect</button>)}
          <button
            className="ghost wide"
            onClick={() => openRoom("")}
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
    <main className="shell room-shell">
      <header className="topbar site-bar">
        <div className="wordmark">
          <button className="icon-btn" aria-label="Back to your rooms" onClick={() => openRoom("")}><ArrowLeft size={19} /></button>
          <div><h1>{snapshot.kind === "group" ? "Telegram voice room" : "Listening room"}</h1>
          <p className="muted small room-subtitle">
            {snapshot.members.length} {snapshot.members.length === 1 ? "listener" : "listeners"}
            {snapshot.expires_at ? ` · ends ${new Date(snapshot.expires_at * 1000).toLocaleTimeString([], {hour: "2-digit", minute: "2-digit"})}` : ""}
          </p></div>
        </div>
        <div className="row">
          <button
            className="icon-btn"
            aria-label="Toggle reduced graphics"
            aria-pressed={reduced}
            title="Toggle reduced graphics"
            onClick={() => setReduced((v) => !v)}
          >
            {reduced ? <Check size={18} /> : <RefreshCw size={18} />}
          </button>
          <button
            className={`icon-btn ${show3d ? "icon-btn-on" : ""}`}
            aria-label="Toggle 3D room view"
            aria-pressed={show3d}
            title="3D room view"
            onClick={() => setShow3d((v) => !v)}
          >
            <Box size={18} />
          </button>
        </div>
      </header>

      {connection !== "online" && (
        <div className="banner banner-warn" role="status">
          <WifiOff size={17} />
          <span className="grow">{connection === "offline" ? "Room offline. Shared controls are disabled." : "Reconnecting to the room…"}</span>
          {connection === "offline" && <button className="ghost" onClick={reconnectRoom}>Reconnect</button>}
        </div>
      )}
      {snapshot.state !== "active" && <p className="banner banner-warn" role="status">
        {snapshot.state === "ended" ? "This room has ended." : "This room is recovering. Shared controls are paused."}
      </p>}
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

      <div className="room-layout">
      <section className="glass player-card" aria-label="Room playback">
        <div className="playing-stage">
          <TrackArt url={snapshot.playback.track?.thumbnail} />
          <div>
            <span className="eyebrow"><AudioLines size={14} /> {snapshot.playback.track ? "NOW PLAYING" : "ON THE DECK"}</span>
            <h2>{snapshot.playback.track?.title || "Nothing playing"}</h2>
            <p>{snapshot.playback.track?.artist || (snapshot.playback.track ? "Unknown artist" : canAddFromApp
              ? "Find a track and add it to the queue."
              : "Add audio you’re allowed to share from the Telegram group.")}</p>
          </div>
        </div>
        <div className="now-playing">
          <div className="np-main">
            <div className="progress" role="progressbar" aria-label="Room playback progress"
              aria-valuenow={Math.round(progress)} aria-valuemin={0} aria-valuemax={100}>
              <div className="progress-fill" style={{ width: `${progress}%` }} />
            </div>
            <p className="clock muted small">
              <span>{formatTime(position)}{duration > 0 ? ` / ${formatTime(duration)}` : ""}</span>
              <span>{snapshot.playback.status}</span>
            </p>
          </div>
          {snapshot.playback.track && (<>
          <button
            className="control-btn control-primary"
            disabled={disabled || !snapshot.permissions.control}
            onClick={() => act(snapshot.playback.status === "playing" ? "pause" : "resume")}
            aria-label={snapshot.playback.status === "playing" ? "Pause room" : "Resume room"}
          >
            {snapshot.playback.status === "playing" ? <Pause /> : <Play />}
          </button>
          <button
            className="control-btn"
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
        <div className="device-panel">
          {snapshot.kind === "group" ? <p className="muted small"><Radio size={15} /> Listen in Telegram voice chat. These playback controls change the shared room.</p> : <>
            <button className="ghost" aria-expanded={showLocal} onClick={() => setShowLocal((v) => !v)}
              disabled={!snapshot.playback.track}>{showLocal ? "Close device player" : "Listen on this device"}</button>
            {showLocal && <YouTubePlayerView playback={snapshot.playback} connected={connection === "online" && snapshot.state === "active"} />}
          </>}
        </div>
      </section>

      <section className="glass card panels">
        <nav className={`panel-tabs${canAddFromApp ? "" : " panel-tabs-group"}`} aria-label="Room sections">
          {(
            [
              ["queue", ListMusic, "Queue"],
              ["people", Users, "People"],
              ["picks", Sparkles, "ML picks"],
              ["library", Library, "Library"],
              ["settings", Settings, "Settings"],
            ] as const
          ).filter(([key]) => canAddFromApp || (key !== "picks" && key !== "library")).map(([key, Icon, label]) => (
            <button
              key={key}
              className={panel === key ? "tab tab-on" : "tab"}
              onClick={() => (key === "picks" ? loadPicks() : setPanel(key))}
              aria-label={label}
              aria-pressed={panel === key}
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
              searchState={searchState}
              search={search}
              disabled={disabled}
              act={act}
            />
          )}
          {panel === "library" && canAddFromApp && (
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
          {panel === "picks" && canAddFromApp && (
            <PicksPanel
              picks={picks}
              status={picksStatus}
              enabled={compassEnabled}
              setEnabled={setCompassEnabled}
              quiet={quiet}
              setQuiet={setQuiet}
              disabled={disabled || !snapshot.permissions.queue}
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

      </div>
      <div className="footer-actions">
        <button className="ghost share-room" onClick={async () => {
          try {
            await navigator.clipboard.writeText(roomId);
            if (selectedRoom.current === roomId) setCopiedRoom(roomId);
          } catch {
            if (selectedRoom.current === roomId) setError("Room ID could not be copied on this device.");
          }
        }}><Copy size={16} /> {copiedRoom === roomId ? "Room ID copied" : "Copy room ID"}</button>
        <button className="ghost" disabled={disabled} onClick={() => act("leave")}>
          <LogOut size={17} /> Leave
        </button>
        {snapshot.permissions.close && (
          <button className="danger" disabled={disabled} onClick={() => {
            if (window.confirm("Close this room for everyone?")) void act("close");
          }}>
            Close room
          </button>
        )}
      </div>
    </main>
  );
}

function cleanError(error: string): string {
  if (/youtube.*(403|bot check)|provider_blocked/i.test(error))
    return "YouTube blocked this request. Open it in YouTube or choose another source.";
  if (/engine_unavailable|voice bind|open stream/i.test(error))
    return "That song could not start. Choose another source or try again later.";
  if (/timed out|deadline/i.test(error)) return "That took too long. Try again.";
  if (/not configured/i.test(error)) return "That is not set up yet.";
  return error.length > 120 ? "Something went wrong. Try again." : error;
}
function ErrorBanner({ error, clear }: { error: string; clear(): void }) {
  return (
    <div className="banner banner-error" role="alert">
      <span>{cleanError(error)}</span>
      <button aria-label="Dismiss error" onClick={clear}>
        <X size={17} />
      </button>
    </div>
  );
}

function Brand() {
  return <span className="brand-icon" aria-hidden="true"><AudioLines size={22} /></span>;
}

function TrackArt({ url }: { url?: string }) {
  const [failed, setFailed] = useState<string>();
  return <span className="track-art" aria-hidden="true">
    <Music2 size={25} />{url && failed !== url && <img loading="lazy" alt="" src={url} onError={() => setFailed(url)} />}
  </span>;
}

type Act = (action: string, payload?: Record<string, unknown>) => void;

function QueuePanel({
  snapshot,
  query,
  setQuery,
  results,
  searchState,
  search,
  disabled,
  act,
}: {
  snapshot: Snapshot;
  query: string;
  setQuery(v: string): void;
  results: Track[];
  searchState: "idle" | "loading" | "done" | "error";
  search(e: FormEvent): void;
  disabled: boolean;
  act: Act;
}) {
  return (
    <div>
      {snapshot.kind === "group" ? <div className="group-source">
        <h2>Add audio in Telegram</h2>
        <p className="muted small">In the Telegram group, reply to audio you’re allowed to share with <code>/play</code>. YouTube isn’t relayed to voice chat.</p>
      </div> : <>
      <h2>Find on YouTube</h2>
      <p className="muted small">The official player runs on each listener’s device, not in Telegram voice chat.</p>
      <form className="search-row" onSubmit={search}>
        <input
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder="Song or URL"
          aria-label="Song or URL"
        />
        <button className="primary" aria-label="Search">
          {searchState === "loading" ? <LoaderCircle size={18} /> : <Search size={18} />}
        </button>
      </form>
      {searchState === "loading" && <p className="muted small" role="status">Searching…</p>}
      {searchState === "done" && results.length === 0 && <p className="muted small"><SearchX size={15} /> No tracks found.</p>}
      {results.length > 0 && (
        <div className="stack">
          {results.map((track) => (
            <div key={track.id} className="list-row result-row">
              <TrackArt url={track.thumbnail} />
              <div className="grow"><p className="truncate">{track.title}</p>
                {track.artist && <p className="muted small truncate">{track.artist}</p>}
              </div>
              {snapshot.permissions.queue && <button className="icon-btn" disabled={disabled}
                onClick={() => act("queue_add", { query: trackQuery(track) })} aria-label={`Queue ${track.title}`}>
                <Plus size={17} />
              </button>}
              {snapshot.permissions.control && <button className="icon-btn" disabled={disabled}
                onClick={() => act("force_play", { query: trackQuery(track) })} aria-label={`Play ${track.title} now`}>
                <Play size={16} />
              </button>}
            </div>
          ))}
        </div>
      )}
      </>}
      <div className="section-head">
        <h2>Up next</h2>
        <span className="muted small">{snapshot.playback.queue.length}</span>
      </div>
      <div className="stack">
        {snapshot.playback.queue.map((track, i) => (
          <div key={`${track.id}-${i}`} className="list-row">
            <span className="muted small track-index">{i + 1}</span>
            <TrackArt url={track.thumbnail} />
            <div className="grow"><p className="truncate">{track.title}</p>
            {track.artist && <p className="muted small truncate">{track.artist}</p>}</div>
          </div>
        ))}
        {!snapshot.playback.queue.length && <p className="muted center-text">The queue is empty.</p>}
      </div>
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
