// dispatcher.cpp — part 1: routing, permissions, helpers, background loops.
#include "dispatcher.hpp"

#include <sys/statvfs.h>
#include <sys/wait.h>
#include <unistd.h>

#include <algorithm>
#include <array>
#include <cctype>
#include <chrono>
#include <csignal>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <ctime>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <random>
#include <thread>
#include <sstream>

#include "scram.hpp"  // base64Encode (TDLib `bytes` fields are base64)
#include "rich_message.hpp"  // Rich Messages engine (TDLib only)
#include "rich_ui.hpp"       // production rich cards (tables/details/badges)
#include "telemetry.hpp"
#include "locales.hpp"

namespace parlay {
namespace {

// Mint a 12-hex-char run id (§1: pl:dl:cancel:<run_id>, 12 hex).
// The downloaders mint their own server run id per POST; the core
// mints its own id for the progress/cancel UI and maps it to the
// server run id once the POST returns.
std::string mintRunId() {
    static std::random_device rd;
    static std::mt19937_64 rng(rd() ^ (std::chrono::steady_clock::now()
                                           .time_since_epoch()
                                           .count()));
    std::uniform_int_distribution<unsigned long long> dist(0, 0xffffffffffffULL);
    unsigned long long v = dist(rng);
    char buf[13];
    std::snprintf(buf, sizeof(buf), "%012llx", v);
    return buf;
}

// Number of UTF-8 code points (JS string length counts UTF-16 units;
// close enough for the inline-mode <3-char rule — the core and vc-ts
// must agree on hint vs search for short queries).
size_t utf8Len(const std::string& s) {
    size_t n = 0;
    for (unsigned char c : s)
        if ((c & 0xC0) != 0x80) ++n;
    return n;
}

// Strip [mm:ss.xx] timestamp prefixes, one per line (LRC -> plain
// lyrics, navidrome §7.9.4 / Music163bot §6.5). Used by the inline
// `l` article; onLyrics keeps its own inline copy (tested path).
std::string stripLrcTimestamps(const std::string& text) {
    std::istringstream in(text);
    std::string line, out;
    while (std::getline(in, line)) {
        while (line.size() > 1 && line[0] == '[') {
            size_t close = line.find(']');
            if (close == std::string::npos) break;
            line = line.substr(close + 1);
        }
        if (!line.empty() && line[0] == ' ') line.erase(0, 1);
        out += line + "\n";
    }
    return out;
}

// Cut to max_chars UTF-8 chars with NO ellipsis (the inventory's
// "first 100 chars" description is literal; truncUtf8's "…" would
// make it 101).
std::string headUtf8(const std::string& s, size_t max_chars) {
    std::string cut = ui_texts::truncUtf8(s, max_chars);
    if (cut.size() >= 3 && cut.substr(cut.size() - 3) == "…")
        cut = cut.substr(0, cut.size() - 3);
    return cut;
}

std::string trim(const std::string& s) {
    size_t b = s.find_first_not_of(" \t\r\n");
    if (b == std::string::npos) return "";
    size_t e = s.find_last_not_of(" \t\r\n");
    return s.substr(b, e - b + 1);
}

std::string fmtDuration(int64_t sec) {
    if (sec <= 0) return "";
    return std::to_string(sec / 60) + ":" +
           (sec % 60 < 10 ? "0" : "") + std::to_string(sec % 60);
}

// "90", "1:30", "1:02:03" -> seconds, -1 when not a time (NoxBeats
// queue_ops.cpp::parse_time).
int parseTime(const std::string& s) {
    if (s.empty() || s.size() > 9) return -1;
    int total = 0, cur = 0, digits = 0;
    for (char ch : s) {
        if (ch >= '0' && ch <= '9') {
            cur = cur * 10 + (ch - '0');
            ++digits;
        } else if (ch == ':' && digits) {
            total = total * 60 + cur;
            cur = 0;
            digits = 0;
        } else {
            return -1;
        }
    }
    return digits ? total * 60 + cur : -1;
}

bool isDigits(const std::string& s) {
    return !s.empty() &&
           std::all_of(s.begin(), s.end(),
                       [](unsigned char c) { return std::isdigit(c); });
}

bool flagOn(const std::string& s) {
    std::string a = s;
    std::transform(a.begin(), a.end(), a.begin(),
                   [](unsigned char c) { return std::tolower(c); });
    return a == "on" || a == "enable" || a == "enabled" || a == "true" ||
           a == "yes" || a == "1";
}
bool flagOff(const std::string& s) {
    std::string a = s;
    std::transform(a.begin(), a.end(), a.begin(),
                   [](unsigned char c) { return std::tolower(c); });
    return a == "off" || a == "disable" || a == "disabled" || a == "false" ||
           a == "no" || a == "0";
}

std::string shellQuote(const std::string& s) {
    std::string out = "'";
    for (char c : s) {
        if (c == '\'') out += "'\\''";
        else out += c;
    }
    out += "'";
    return out;
}

std::string runShell(const std::string& cmd, int timeout_sec, int& code_out) {
    // Bounded shell run (NoxBeats util::exec shape): timeout + capture.
    std::string full = "timeout " + std::to_string(timeout_sec) + " sh -c " +
                       shellQuote(cmd) + " 2>&1";
    FILE* p = popen(full.c_str(), "r");
    if (!p) {
        code_out = -1;
        return "";
    }
    std::string out;
    std::array<char, 4096> buf{};
    while (size_t n = fread(buf.data(), 1, buf.size(), p))
        out.append(buf.data(), n);
    int rc = pclose(p);
    code_out = WIFEXITED(rc) ? WEXITSTATUS(rc) : -1;
    return out;
}

// --- Spotify companion cards (§9-E8, §6.10–§6.11) --------------------------
// Rendered here in the core (ui_texts.hpp owns no companion-card
// builder — the cards were owned by spotify-rust). Emoji-free, Bot API
// HTML only. Every field is read defensively: the contract shape and
// the old service shape differ in names (`audio_features` vs
// `features`, `lyrics_url` vs `lyrics_link`, `profane_words` vs
// `profanity`) and in `disliked_by` / `ignored_by` ([UserId] arrays
// in the contract, integer counts in the old code, §10-D6) — the card
// shows the count either way and never a faked value.
std::string spotifyDetailsText(const Json& d) {
    const Json* track = d.find("track");
    std::string title = track && track->find("title")
                            ? track->find("title")->asString()
                            : "?";
    std::string artist = track && track->find("artist")
                             ? track->find("artist")->asString()
                             : "";
    std::string album = track && track->find("album")
                            ? track->find("album")->asString()
                            : "";
    std::string out = "<b>" + ui_texts::htmlEscape(title) + "</b>";
    if (!artist.empty())
        out += "\n" + ui_texts::htmlEscape(artist);
    if (!album.empty())
        out += "\nAlbum: " + ui_texts::htmlEscape(album);
    const Json* feat = d.find("audio_features");
    if (!feat) feat = d.find("features");
    if (feat && !feat->isNull()) {
        std::string key = feat->find("key") ? feat->find("key")->asString()
                                            : "Unknown";
        std::string mod = feat->find("modality")
                              ? feat->find("modality")->asString()
                              : "Unknown";
        double tempo = feat->find("tempo_bpm")
                           ? feat->find("tempo_bpm")->asDouble()
                           : 0.0;
        auto pct = [&](const char* k) {
            double v = feat->find(k) ? feat->find(k)->asDouble() : 0.0;
            return static_cast<int>(v * 100.0 + 0.5);
        };
        char tb[32];
        std::snprintf(tb, sizeof tb, "%.0f", tempo);
        out += "\n\nKey " + ui_texts::htmlEscape(key) + " " +
               ui_texts::htmlEscape(mod) + " · " + tb + " BPM";
        out += "\nAcoustic " + std::to_string(pct("acousticness")) + "%";
        out += "\nDanceability " + std::to_string(pct("danceability")) + "%";
        out += "\nEnergy " + std::to_string(pct("energy")) + "%";
        out += "\nInstrumentalness " +
               std::to_string(pct("instrumentalness")) + "%";
        out += "\nLive performance " + std::to_string(pct("liveness")) + "%";
        out += "\nSpeech-like " + std::to_string(pct("speechiness")) + "%";
        out += "\nPositivity " + std::to_string(pct("valence")) + "%";
    }
    auto countOf = [](const Json* v) -> int64_t {
        if (!v || v->isNull()) return 0;
        if (v->isArray()) return static_cast<int64_t>(v->size());
        return v->asInt();
    };
    out += "\n\nDisliked by " +
           std::to_string(countOf(d.find("disliked_by"))) + " people";
    out += "\nIgnored by " +
           std::to_string(countOf(d.find("ignored_by"))) + " people";
    const Json* genres = d.find("genres");
    if (genres && genres->isArray() && genres->size() > 0) {
        out += "\nGenres: ";
        bool first = true;
        for (const auto& g : genres->asArray()) {
            if (!first) out += ", ";
            first = false;
            out += ui_texts::htmlEscape(g.asString());
        }
    }
    const Json* prof = d.find("profanity");
    if (!prof) prof = d.find("profane_words");
    if (prof && !prof->isNull()) {
        if (prof->isArray() && prof->size() > 0) {
            out += "\nProfanity: ";
            bool first = true;
            for (const auto& w : prof->asArray()) {
                if (!first) out += ", ";
                first = false;
                out += ui_texts::htmlEscape(w.asString());
            }
        } else if (!prof->isArray() && !prof->asString().empty()) {
            out += "\nProfanity " + ui_texts::htmlEscape(prof->asString());
        }
    }
    const Json* lang = d.find("language");
    if (lang && !lang->isNull() && !lang->asString().empty())
        out += "\nLanguage: " + ui_texts::htmlEscape(lang->asString());
    const Json* lyrics = d.find("lyrics");
    if (lyrics && !lyrics->isNull() && !lyrics->asString().empty())
        out += "\n\n" + ui_texts::htmlEscape(lyrics->asString());
    else
        out += "\n\nNo lyrics found";
    const Json* link = d.find("lyrics_url");
    if (!link) link = d.find("lyrics_link");
    if (link && !link->isNull() && !link->asString().empty())
        out += "\n<a href=\"" + ui_texts::htmlEscape(link->asString()) +
               "\">Lyrics</a>";
    return out;
}

std::string spotifyAnalyzeText(const Json& d) {
    std::string analysis = d.find("analysis") ? d.find("analysis")->asString()
                                              : "";
    std::string out = "<b>Lyrics analysis</b>";
    if (!analysis.empty())
        out += "\n\n" + ui_texts::htmlEscape(analysis);
    const Json* words = d.find("profane_words");
    if (words && words->isArray() && words->size() > 0) {
        out += "\n\nProfane words: ";
        bool first = true;
        for (const auto& w : words->asArray()) {
            if (!first) out += ", ";
            first = false;
            out += ui_texts::htmlEscape(w.asString());
        }
    } else {
        out += "\n\nNo profanity found.";
    }
    return out;
}

}  // namespace

std::string Dispatcher::lowerStr(std::string s) {
    std::transform(s.begin(), s.end(), s.begin(),
                   [](unsigned char c) { return std::tolower(c); });
    return s;
}

std::vector<std::string> Dispatcher::splitArgs(const std::string& args) {
    std::vector<std::string> out;
    std::istringstream ss(args);
    std::string w;
    while (ss >> w) out.push_back(w);
    return out;
}

Dispatcher::Dispatcher(const Config& cfg, TelegramSender& tg, IpcClient& ipc,
                       Store& store, TdLibClient& assistant,
                       RateLimiter& limiter,
                       const std::string& bot_username)
    : cfg_(cfg),
      tg_(tg),
      ipc_(ipc),
      store_(store),
      assistant_(assistant),
      limiter_(limiter),
      bot_username_(bot_username) {
    // Seed env sudoers into the store (NoxBeats load_runtime_sets()).
    for (int64_t id : cfg_.sudo_ids)
        store_.sadd("sudoers", std::to_string(id));
    registerCommands();
}

void Dispatcher::registerCommands() {
    auto add = [&](std::vector<std::string> cmds, Scope scope, Perm perm,
                   Handler fn) {
        routes_.push_back({std::move(cmds), scope, perm, std::move(fn)});
    };
    // Playback / queue (NoxBeats cmd/play.cpp, playback.cpp, queue_ops.cpp).
    add({"play", "playforce", "playnext", "vplay", "vplayforce"}, Scope::Group,
        Perm::Everyone, [this](const CommandContext& c) { onPlay(c); });
    add({"mix"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onMix(c); });
    add({"playplaylist"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onPlayPlaylist(c); });
    add({"skip", "next"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onSkip(c); });
    add({"previous", "prev", "back"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onPrevious(c); });
    add({"request", "vote"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onRequestVote(c); });
    add({"autoplay-skip", "askip"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onAutoplaySkip(c); });
    add({"pause"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onPause(c); });
    add({"resume"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onResume(c); });
    add({"end", "stop"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onStop(c); });
    add({"loop"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onLoop(c); });
    add({"seek", "seekback"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onSeek(c); });
    add({"queue", "playing"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onQueue(c); });
    add({"clear"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onClear(c); });
    add({"restore"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onRestore(c); });
    add({"remove"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onRemove(c); });
    add({"move"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onMove(c); });
    add({"shuffle"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onShuffle(c); });
    add({"pos"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onPos(c); });
    add({"jump"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onJump(c); });
    add({"speed"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onSpeed(c); });
    add({"bass"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onBass(c); });
    add({"mute", "unmute"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onMute(c); });
    add({"volume"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onVolume(c); });
    add({"replay"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onReplay(c); });
    add({"player"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onPlayer(c); });
    // Listen rooms (step 4): personal in DM, group room in groups.
    add({"room"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onRoom(c); });
    add({"rooms"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onRooms(c); });
    add({"lyrics", "lyric"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onLyrics(c); });
    add({"recognize"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onRecognize(c); });
    // Search / download / radio / share / engine.
    add({"search"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onSearch(c); });
    add({"genre", "genres"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onGenre(c); });
    add({"download"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onDownload(c); });
    add({"radio"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onRadio(c); });
    add({"share"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onShare(c); });
    add({"engine"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onEngine(c); });
    // Playlists.
    add({"addplaylist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onAddPlaylist(c); });
    add({"playlist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onPlaylist(c); });
    add({"rmplaylist", "clearplaylist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onRmPlaylist(c); });
    // Named playlists (Parvati/TgMusicBot model, §17).
    add({"createplaylist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onCreatePlaylist(c); });
    add({"deleteplaylist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onDeletePlaylist(c); });
    add({"addtoplaylist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onAddToPlaylist(c); });
    add({"removefromplaylist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onRemoveFromPlaylist(c); });
    add({"playlistinfo"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onPlaylistInfo(c); });
    add({"myplaylists"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onMyPlaylists(c); });
    // Radio lifecycle (§21).
    add({"new"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onNewRadio(c); });
    add({"destroy"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onDestroyRadio(c); });
    add({"manage"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onManageRadio(c); });
    // New Phase 9 commands (§2/§16/§9).
    add({"menu"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onMenu(c); });
    add({"id"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onId(c); });
    add({"keyboard"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onKeyboard(c); });
    add({"about"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onAbout(c); });
    add({"status"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onStatus(c); });
    add({"now"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onNow(c); });
    add({"repo"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onRepo(c); });
    // Step 5: Compass (Parlay companion command).
    add({"compass"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onCompass(c); });
    add({"download-settings"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onDownloadSettings(c); });
    // ML companion (step 6): recommendations + taste prefs. Any
    // scope: DM recs render the same card; Play needs a group.
    add({"mood", "recs"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onMood(c); });
    add({"never"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onNever(c); });
    add({"anchor"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onAnchor(c); });
    add({"adventurous"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onAdventurous(c); });
    add({"why"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onWhy(c); });
    add({"digest"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onDigest(c); });
    add({"journal"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onJournal(c); });
    add({"feellike"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onFeelLike(c); });
    add({"listen"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onListenTo(c); });
    // Settings / chat settings / autoplay / channel play.
    add({"start"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onStart(c); });
    add({"help"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onHelp(c); });
    add({"playmode"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onPlaymode(c); });
    add({"settings"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onSettings(c); });
    add({"quality"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onQuality(c); });
    add({"lang", "language"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onLang(c); });
    add({"adminmode"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onAdminmode(c); });
    add({"cmddelete"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onCmdDelete(c); });
    add({"cleanmode"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onCleanmode(c); });
    add({"nothumb"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onThumb(c); });
    add({"thumbnail", "thumb"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onThumb(c); });
    add({"autoplay"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onAutoplay(c); });
    add({"channelplay"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onChannelplay(c); });
    add({"userbot"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onUserbot(c); });
    // Assistant pool fleet commands (TODO1-B, TgMusicBot devs.go).
    add({"clearass", "clearassistants"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onClearAss(c); });
    add({"leaveall"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onLeaveAll(c); });
    add({"join"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onJoin(c); });
    // Live voice (unification step 3): Gemini Live in the VC.
    add({"live"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onLive(c); });
    add({"tem"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onTem(c); });
    // Admin / sudo / broadcast / tools.
    add({"auth", "unauth"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onAuth(c); });
    add({"authlist"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onAuthlist(c); });
    add({"admincache", "reload"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onAdmincache(c); });
    add({"blacklist", "unblacklist", "whitelist"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onBlacklist(c); });
    add({"blacklisted"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onBlacklisted(c); });
    add({"addsudo", "delsudo", "rmsudo"}, Scope::Any, Perm::Owner,
        [this](const CommandContext& c) { onAddSudo(c); });
    add({"listsudo", "sudolist"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onListSudo(c); });
    add({"ac", "activevc"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onActiveVc(c); });
    add({"broadcast"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onBroadcast(c); });
    // TgMusicBot load.go stop_gcast/stop_broadcast: stop a running
    // broadcast by command, not only by its cancel button.
    add({"stop_gcast", "stop_broadcast"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onStopBroadcast(c); });
    add({"maintenance"}, Scope::Any, Perm::Owner,
        [this](const CommandContext& c) { onMaintenance(c); });
    add({"autoleave"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onAutoleave(c); });
    add({"json"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onJson(c); });
    add({"speedtest"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onSpeedtest(c); });
    add({"bug"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onBug(c); });
    add({"privacy"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onPrivacy(c); });
    add({"alive", "ping"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onPing(c); });
    add({"stats"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onStats(c); });
    add({"streamstats", "stream"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onStreamStats(c); });
    add({"eval", "ev", "sh", "exec"}, Scope::Any, Perm::Owner,
        [this](const CommandContext& c) { onEval(c); });
    add({"logs"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onLogs(c); });
    add({"logger"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onLogger(c); });
    add({"restart"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onRestart(c); });
    // Library / cache tools (Package 1, §9-E5/E6/E7): sudo-only admin
    // commands that post the existing backend actions.
    add({"rmcache"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onRmcache(c); });
    add({"scan"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onScan(c); });
    add({"sharescan"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onShareScan(c); });
    // Step 7: idle-download cleanup (TgMusicBot/Navidrome-bot).
    add({"cleanup"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onCleanup(c); });
    // Soulseek PM forwarding (music-bot soulseek_chat.py):
    // operator-only, DM surface.
    add({"chat"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onSoulseekChat(c); });
    // Port group B (items 11-16): NetEase QR login, cache chat,
    // library browse/maintain/retag, cross-service resolve,
    // upload/import intake.
    add({"nelogin"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onNelogin(c); });
    add({"setcachechat"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onSetCacheChat(c); });
    add({"library"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onLibrary(c); });
    add({"maintain"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onMaintain(c); });
    add({"retag"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onRetag(c); });
    add({"resolve"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onResolve(c); });
    add({"upload"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onUpload(c); });
    add({"import"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onImport(c); });
    // TODO1 group D: moderation, welcome/notes/filters, chatbot,
    // inbox, thread voting, anti-spam, companion, programme, guest.
    add({"warn", "warnings", "resetwarn", "ban", "unban", "kick",
         "promote", "demote", "pin", "unpin", "purge"},
        Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onModeration(c); });
    add({"welcome"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onWelcome(c); });
    add({"save", "get", "notes", "clearnote"}, Scope::Group,
        Perm::Everyone,
        [this](const CommandContext& c) { onNotes(c); });
    add({"filter", "filters", "stopfilter", "clearfilters"},
        Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onFilters(c); });
    add({"chatbot", "gchatbot", "resetbot", "clearchat"}, Scope::Any,
        Perm::Everyone,
        [this](const CommandContext& c) { onChatbot(c); });
    add({"inbox", "myinbox"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onInbox(c); });
    add({"votechat"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onVoteChat(c); });
    add({"antispam"}, Scope::Any, Perm::Sudo,
        [this](const CommandContext& c) { onAntispam(c); });
    add({"skippage", "magic", "profanity", "addwhitelist",
         "rmwhitelist", "listwhitelist"},
        Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onCompanion(c); });
    add({"programme", "program", "podcast"}, Scope::Any,
        Perm::Everyone,
        [this](const CommandContext& c) { onProgramme(c); });
    add({"guest"}, Scope::Any, Perm::Everyone,
        [this](const CommandContext& c) { onGuest(c); });
    // RTMP.
    add({"setrtmp"}, Scope::Private, Perm::Everyone,
        [this](const CommandContext& c) { onSetRtmp(c); });
    add({"stream"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onStream(c); });
    add({"streamstop"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onStreamStop(c); });
    add({"streamstatus"}, Scope::Group, Perm::Everyone,
        [this](const CommandContext& c) { onStreamStatus(c); });

    // Aliases (NoxBeats cmd/common.cpp::aliases()).
    aliases_ = {
        {"p", "play"}, {"fplay", "playforce"}, {"forceplay", "playforce"},
        {"fvplay", "vplayforce"}, {"vfplay", "vplayforce"},
        {"q", "queue"}, {"aplay", "autoplay"}, {"setloop", "loop"},
        {"setspeed", "speed"}, {"speedup", "speed"},
        {"position", "pos"}, {"addauth", "auth"}, {"delauth", "unauth"},
        {"removeauth", "unauth"}, {"sudoers", "sudolist"},
        {"listsudo", "sudolist"}, {"sudoadd", "addsudo"},
        {"addsudoer", "addsudo"}, {"delsudoer", "delsudo"},
        {"sudodel", "delsudo"}, {"remsudo", "delsudo"},
        {"sudorem", "delsudo"}, {"dropsudo", "delsudo"},
        {"unsudo", "delsudo"}, {"blockuser", "blacklist"},
        {"blacklistuser", "blacklist"}, {"blackuser", "blacklist"},
        {"bluser", "blacklist"}, {"blockchat", "blacklist"},
        {"blacklistchat", "blacklist"}, {"blackchat", "blacklist"},
        {"blchat", "blacklist"}, {"unblockuser", "unblacklist"},
        {"unblacklistuser", "unblacklist"}, {"unbluser", "unblacklist"},
        {"whitelistuser", "unblacklist"}, {"unblockchat", "unblacklist"},
        {"unblacklistchat", "unblacklist"}, {"unblackchat", "unblacklist"},
        {"whitechat", "unblacklist"}, {"unblchat", "unblacklist"},
        {"blocked", "blacklisted"}, {"gcast", "broadcast"},
        {"bcast", "broadcast"}, {"active", "ac"}, {"activevoice", "ac"},
        {"log", "logs"}, {"bash", "sh"}, {"shell", "sh"},
        {"nothumbs", "nothumb"}, {"commanddelete", "cmddelete"},
        {"bassboost", "bass"}, {"listplaylist", "playlist"},
        {"myplaylist", "playlist"}, {"playlists", "playlist"},
        {"mylist", "playlist"}, {"delplaylist", "rmplaylist"},
        {"removeplaylist", "rmplaylist"}, {"pplaylist", "playplaylist"},
        {"plplay", "playplaylist"}, {"playmylist", "playplaylist"},
        {"saveplaylist", "addplaylist"}, {"addsong", "addplaylist"},
        {"maint", "maintenance"}, {"spt", "speedtest"},
        {"assistant", "userbot"}, {"userbotjoin", "userbot"},
        {"assistantjoin", "userbot"},
        {"setcplay", "channelplay"}, {"rtmp", "setrtmp"},
        // s-aliases (TgMusicBot load.go: s + name for every command
        // in SupportsSilence): the same handler, with only the
        // success message suppressed (see silent_aliases_).
        {"splay", "play"}, {"sskip", "skip"}, {"sstop", "stop"},
        {"spause", "pause"}, {"sresume", "resume"},
        {"sp", "play"}, {"sfplay", "playforce"}, {"sfp", "playforce"},
        {"svplay", "vplay"}, {"sv", "vplay"}, {"sfvplay", "vplayforce"},
        {"sfvp", "vplayforce"}, {"smute", "mute"}, {"sunmute", "unmute"},
        {"send", "stop"}, {"sseek", "seek"}, {"sloop", "loop"},
        {"sremove", "remove"}, {"smix", "mix"}, {"squeue", "queue"},
        {"fp", "playforce"}, {"fvp", "vplayforce"}, {"v", "vplay"},
        {"av", "activevc"}, {"active_vc", "activevc"},
        {"auths", "authlist"}, {"rmauth", "unauth"},
        {"authorize", "auth"}, {"authusers", "authlist"},
        {"delauthuser", "unauth"}, {"setting", "settings"},
        {"plistinfo", "playlistinfo"}, {"source", "repo"},
    };
    silent_aliases_ = {"splay", "sskip", "sstop", "spause", "sresume",
                       "sp", "sfplay", "sfp", "svplay", "sv", "sfvplay",
                       "sfvp", "smute", "sunmute", "send", "sseek",
                       "sloop", "sremove", "smix", "squeue"};
    // c-commands (NoxBeats channel_commands()): name -> (base, is_play).
    channel_cmds_ = {
        {"cplay", {"play", true}}, {"vcplay", {"vplay", true}},
        {"cvplay", {"vplay", true}}, {"cfplay", {"playforce", true}},
        {"fcplay", {"playforce", true}}, {"cforceplay", {"playforce", true}},
        {"cplayforce", {"playforce", true}}, {"fvcplay", {"vplayforce", true}},
        {"fvplay", {"vplayforce", true}}, {"vcplayforce", {"vplayforce", true}},
        {"cpause", {"pause", false}}, {"cresume", {"resume", false}},
        {"cmute", {"mute", false}}, {"cunmute", {"unmute", false}},
        {"cskip", {"skip", false}}, {"caskip", {"autoplay-skip", false}},
        {"cstop", {"stop", false}},
        {"cend", {"stop", false}}, {"cqueue", {"queue", false}},
        {"cclear", {"clear", false}}, {"cremove", {"remove", false}},
        {"cmove", {"move", false}}, {"crestore", {"restore", false}},
        {"cpos", {"pos", false}}, {"cposition", {"pos", false}},
        {"cseek", {"seek", false}}, {"cseekback", {"seekback", false}},
        {"cjump", {"jump", false}}, {"cbass", {"bass", false}},
        {"cbassboost", {"bass", false}}, {"cspeed", {"speed", false}},
        {"csetspeed", {"speed", false}}, {"cspeedup", {"speed", false}},
        {"creplay", {"replay", false}}, {"cloop", {"loop", false}},
        {"csetloop", {"loop", false}}, {"cshuffle", {"shuffle", false}},
        {"cplayer", {"player", false}}, {"cjoin", {"userbot", false}},
        {"creload", {"reload", false}},
    };
}

bool Dispatcher::forwardShareMedia(const TgMessage& msg) {
    if (!msg.has_media || msg.chat.type != "private") return false;
    auto target = store_.getExpiring("sharetarget:" + std::to_string(msg.from.id));
    if (!target) return false;
    int64_t target_id = 0;
    try {
        target_id = std::stoll(*target);
    } catch (...) {
        return false;
    }
    if (target_id == 0) return false;
    CommandContext ctx;
    ctx.message = msg;
    ctx.command = "share";
    // Block store (feel-me blacklist, audit 2026-12-13 item 26):
    // a report blocks the (reporter, reported) pair; the legacy
    // global shareblocked set is still honoured for blocks
    // recorded before the pair store existed.
    if (store_.sismember("shareblocked", std::to_string(msg.from.id)) ||
        store_.sismember("shareblockpair",
                         std::to_string(target_id) + ":" +
                             std::to_string(msg.from.id))) {
        replyHtml(ctx, ui_texts::fmt(
                           ui_texts::kShareBlocked,
                           {{"name", ui_texts::htmlEscape(
                                         tg_.getUserMention(target_id))}}));
        return true;
    }
    std::string err;
    bool ok = false;
    if (msg.media_kind == "audio" || msg.media_kind == "voice") {
        int64_t sent = tg_.sendAudio(
            target_id, msg.media_file_id, "",
            ui_texts::shareReceivedKeyboard(
                std::to_string(msg.from.id),
                std::to_string(msg.message_id),
                msg.media_file_unique_id),
            &err);
        ok = sent > 0;
    } else {
        // Video / video note / document: no send-by-file_id call
        // exists for these, so forward the message itself (no
        // feedback buttons).
        ok = tg_.forwardMessage(target_id, msg.chat.id, msg.message_id);
    }
    if (ok) {
        // feel-me LOG history row (item 26).
        store_.sadd("sharehist",
                    "log:" + std::to_string(msg.from.id) + ":" +
                        std::to_string(target_id) + ":" +
                        std::to_string(msg.message_id) + ":" +
                        msg.media_file_unique_id);
        store_.del("sharetarget:" + std::to_string(msg.from.id));
        replyHtml(ctx, ui_texts::kShareSent);
    } else {
        reply(ctx, "Could not send the music" +
                       (err.empty() ? "." : ": " + err));
    }
    return true;
}

// Phase 1 telemetry helpers (t_dispatch_to_ipc).
// Receipt timestamp for a context, falling back to "now" when the
// context was built outside handleMessage (no receipt recorded).
static int64_t receiptUs(const CommandContext& ctx) {
    return ctx.receipt_us != 0 ? ctx.receipt_us : telemetry::nowUs();
}

// One t_dispatch_to_ipc line for a /play. dispatch_to_post_us /
// post_to_response_us are present only when a backend IPC post was
// issued; paths with no IPC post (replied file, usage error) carry
// ipc=none instead. The single backend is identified by
// transport=uds.
static void emitDispatchToIpc(int64_t total_us, int64_t dispatch_to_post_us,
                       int64_t post_to_response_us, int64_t chat_id,
                       bool ok, const std::string& error) {
    std::vector<std::pair<std::string, std::string>> f;
    if (dispatch_to_post_us >= 0) {
        f.emplace_back("dispatch_to_post_us",
                       std::to_string(dispatch_to_post_us));
        f.emplace_back("post_to_response_us",
                       std::to_string(post_to_response_us));
    } else {
        f.emplace_back("ipc", "none");
    }
    f.emplace_back("action", "play");
    f.emplace_back("chat_id", std::to_string(chat_id));
    f.emplace_back("transport", "uds");
    f.emplace_back("ok", ok ? "1" : "0");
    if (!error.empty()) f.emplace_back("error", telemetry::sanitize(error));
    telemetry::emit("t_dispatch_to_ipc", total_us, f);
}

// Template substitution for the start/help/stopped cards. These were
// sent raw, so "{user}"/"{support}" rendered literally on the phone.
std::string Dispatcher::startPmText(const TgUser& user) const {
    std::string name = user.first_name.empty() ? "there" : user.first_name;
    return ui_texts::fmt(ui_texts::kStartPm,
                         {{"user", ui_texts::htmlEscape(name)},
                          {"bot", ui_texts::htmlEscape(bot_username_)}});
}
std::string Dispatcher::helpMenuText() const {
    std::string support = cfg_.support_url.empty()
                              ? "https://t.me/" + bot_username_
                              : cfg_.support_url;
    return ui_texts::fmt(ui_texts::kHelpMenu, {{"support", support}});
}
std::string Dispatcher::stoppedCardText(const TgCallbackQuery& cq) const {
    std::string name = displayName(cq.from);
    if (name.empty() || name == "0") name = "you";
    return ui_texts::fmt(ui_texts::kStoppedCard,
                         {{"user", ui_texts::htmlEscape(name)}});
}

void Dispatcher::handleMessage(const TgMessage& msg) {
    // Phase 1 telemetry: command receipt. The routing CommandContext
    // below carries this into the handlers; t_dispatch_to_ipc
    // measures from here to the engine IPC post.
    const int64_t receipt_us = telemetry::nowUs();
    // Service messages first (NoxBeats on_new_members / on_video_chat).
    if (!msg.new_chat_members.empty()) {
        if (msg.chat.type != "supergroup") {
            tg_.leaveChat(msg.chat.id);
            return;
        }
        for (const auto& u : msg.new_chat_members) {
            if (bot_id_ != 0 && u.id == bot_id_) {
                store_.sadd("chats", std::to_string(msg.chat.id));
                logToLogger("Bot added to chat " +
                            std::to_string(msg.chat.id));
                // Greet the group with the start card (§2). The
                // service message id is not a reply target.
                CommandContext ctx;
                ctx.message = msg;
                ctx.message.message_id = 0;
                ctx.command = "start";
                replyKb(ctx, ui_texts::kBotAdded,
                        ui_texts::startGroupKeyboard(cfg_.updates_url,
                                                     cfg_.support_url));
            } else if (isOwner(u.id)) {
                CommandContext ctx;
                ctx.message = msg;
                ctx.message.message_id = 0;
                ctx.command = "start";
                replyHtml(ctx, ui_texts::fmt(ui_texts::kOwnerJoined, {{"user", ui_texts::htmlEscape(u.first_name)}}));
            } else if (isSudo(u.id)) {
                CommandContext ctx;
                ctx.message = msg;
                ctx.message.message_id = 0;
                ctx.command = "start";
                replyHtml(ctx, ui_texts::fmt(ui_texts::kSudoJoined, {{"user", ui_texts::htmlEscape(u.first_name)}}));
            } else if (!u.is_bot) {
                // TODO1-D welcome (Parvati): per-chat on/off/custom.
                auto w = store_.get("welcome:" +
                                    std::to_string(msg.chat.id));
                if (w && *w != "off") {
                    CommandContext ctx;
                    ctx.message = msg;
                    ctx.message.message_id = 0;
                    ctx.command = "welcome";
                    std::string text = *w == "on"
                                           ? trChat(msg.chat.id, "welcome")
                                           : *w;
                    size_t pos = text.find("{user}");
                    if (pos != std::string::npos)
                        text.replace(pos, 6, u.first_name.empty()
                                                 ? "there"
                                                 : u.first_name);
                    reply(ctx, text);
                }
            }
        }
    }
    if (msg.video_chat_started || msg.video_chat_ended) {
        // Auto-end: a voice chat ending kills the session (tools.cpp).
        // The backend owns the call, so a vc.stop tells it to end the
        // session; the core holds no audio of its own to stop.
        setCallActive(msg.chat.id, false);
        vcCall({msg, "stop", "", false}, "stop",
               Json::objectOf({{"chat_id", Json(msg.chat.id)}}));
        CommandContext ctx;
        ctx.message = msg;
        ctx.message.message_id = 0;
        ctx.command = "start";
        replyHtml(ctx, msg.video_chat_started ? ui_texts::kVcStarted
                                              : ui_texts::kVcEndedStop);
        return;
    }
    if (!msg.has_text) {
        // Media with no caption: the share-target forward (§22) is a
        // DM flow. Other media is ignored.
        if (forwardShareMedia(msg)) return;
        return;
    }

    // Plain-text triggers that are not commands.
    std::string text0 = msg.text;
    // A captioned media message goes to the pending share target
    // first (§22); the caption is not a pending-state reply.
    if (msg.has_media && forwardShareMedia(msg)) return;
    // Reply-a-number search pick (§7): a bare number with an active
    // search session plays that result (DM or group).
    if (!text0.empty() && text0.front() != '/' && isDigits(trim(text0))) {
        std::string query;
        Json results;
        if (loadSearchSession(msg.from.id, query, results)) {
            int n = std::stoi(trim(text0));
            if (n >= 1 && n <= static_cast<int>(results.size())) {
                TgCallbackQuery cq;
                cq.chat_id = msg.chat.id;
                cq.from = msg.from;
                auto sm = store_.get("searchmsg:" +
                                     std::to_string(msg.from.id));
                if (sm) {
                    try {
                        cq.has_message = true;
                        cq.message_id = std::stoll(*sm);
                    } catch (...) {
                    }
                }
                std::string err;
                if (playSearchPick(cq, msg.from.id, n, err)) return;
            }
        }
    }
    // Pending-state text flows (DM only): the download-settings
    // template prompt, share feedback, and a pending share target
    // that got text instead of music. Commands (leading '/') are
    // never swallowed by these.
    if (msg.chat.type == "private" && !text0.empty() &&
        text0.front() != '/') {
        int64_t user = msg.from.id;
        CommandContext ctx;
        ctx.message = msg;
        // 1. Download-settings template prompt (§9).
        if (store_.getExpiring("dlset_tpl_pending:" + std::to_string(user))) {
            store_.del("dlset_tpl_pending:" + std::to_string(user));
            auto cur = store_.get("dlset:" + std::to_string(user));
            std::string fmt_v = "mp3", yt_v = "0", tpl_v = text0;
            if (cur) {
                std::istringstream in(*cur);
                std::getline(in, fmt_v);
                std::getline(in, yt_v);
            }
            std::string prefs_err;
            if (!syncDownloadPrefs(user, fmt_v, yt_v == "1", tpl_v,
                                   prefs_err)) {
                ctx.command = "download-settings";
                reply(ctx, "Could not save the template — " + prefs_err);
                return;
            }
            store_.set("dlset:" + std::to_string(user),
                       fmt_v + "\n" + yt_v + "\n" + tpl_v);
            ctx.command = "download-settings";
            replyKb(ctx, ui_texts::fmt(ui_texts::kDlSettingsTemplate,
                                       {{"template",
                                         ui_texts::htmlEscape(tpl_v)}}),
                    ui_texts::dlSettingsIndexKeyboard());
            return;
        }
        // 2. Share feedback text (§22): forward to the original
        // sender as a reply to the shared audio.
        auto fb = store_.getExpiring("sharefb:" + std::to_string(user));
        if (fb) {
            std::string sender, msg_id, fuid;
            {
                size_t a = fb->find(':');
                size_t b = a == std::string::npos
                               ? std::string::npos
                               : fb->find(':', a + 1);
                if (a != std::string::npos && b != std::string::npos) {
                    sender = fb->substr(0, a);
                    msg_id = fb->substr(a + 1, b - a - 1);
                    fuid = fb->substr(b + 1);
                }
            }
            store_.del("sharefb:" + std::to_string(user));
            ctx.command = "share";
            if (sender.empty() || msg_id.empty()) {
                replyHtml(ctx, ui_texts::kShareFeedbackSent);
                return;
            }
            int64_t sender_id = 0, orig_msg = 0;
            try {
                sender_id = std::stoll(sender);
                orig_msg = std::stoll(msg_id);
            } catch (...) {
            }
            if (sender_id == 0 || orig_msg == 0) {
                replyHtml(ctx, ui_texts::kShareFeedbackSent);
                return;
            }
            // Dedup + block (feel-me history/blacklist, item 26):
            // one feedback per (recipient, sender, message, file);
            // a sender who reported/blocked this recipient gets
            // no feedback from them.
            std::string hist = "feedback:" + std::to_string(user) +
                               ":" + sender + ":" + msg_id + ":" + fuid;
            if (store_.sismember("sharehist", hist)) {
                replyHtml(ctx, ui_texts::kShareFeedbackAlready);
                return;
            }
            if (store_.sismember("shareblocked",
                                 std::to_string(user)) ||
                store_.sismember("shareblockpair",
                                 sender + ":" + std::to_string(user))) {
                replyHtml(ctx, ui_texts::kShareFeedbackBlocked);
                return;
            }
            std::string err;
            std::string fwd = "Feedback from " +
                              ui_texts::htmlEscape(
                                  displayName(msg.from)) +
                              ":\n" + ui_texts::htmlEscape(text0);
            if (tg_.sendMessageHtml(sender_id, fwd, InlineKeyboard{},
                                    orig_msg, &err) < 0) {
                reply(ctx, "Could not send the feedback: " + err);
                return;
            }
            // Record only after a successful send, so a failed
            // delivery can be retried (feel-me set_history after
            // the relay).
            store_.sadd("sharehist", hist);
            replyHtml(ctx, ui_texts::kShareFeedbackSent);
            return;
        }
        // 3. A pending share target that got text instead of music.
        if (store_.getExpiring("sharetarget:" + std::to_string(user))) {
            if (lowerStr(trim(text0)) == "cancel") {
                store_.del("sharetarget:" + std::to_string(user));
                reply(ctx, "Sharing cancelled.");
                return;
            }
            ctx.command = "share";
            replyHtml(ctx, ui_texts::fmt(
                               ui_texts::kUnhandledText,
                               {{"list", availableCommandsList(
                                             isSudo(user), isOwner(user))}}));
            return;
        }
    }
    // Delete trigger (any chat): "delete:<path>" (§25).
    if (text0.rfind("delete:", 0) == 0) {
        std::string path = trim(text0.substr(7));
        if (path.empty()) return;
        CommandContext ctx;
        ctx.message = msg;
        ctx.command = "delete";
        if (path.find("..") != std::string::npos) {
            reply(ctx, ui_texts::kDelInvalidPath);
            return;
        }
        if (path.find('/') == std::string::npos) {
            reply(ctx, ui_texts::kDelTopLevel);
            return;
        }
        replyKb(ctx, ui_texts::deleteConfirmTrackText(path),
                ui_texts::deleteConfirmKeyboard(path));
        return;
    }
    // Soulseek PM reply: a DM reply to a forwarded Soulseek
    // message goes back to that peer. handled=false (not a
    // forwarded message) falls through to the start card.
    if (msg.chat.type == "private" && msg.has_reply_to &&
        msg.reply_to_message_id != 0 && !trim(text0).empty() &&
        text0.front() != '/') {
        IpcResult r = ipc_.post(
            "soulseek.chat.reply",
            Json::objectOf(
                {{"user_id", Json(msg.from.id)},
                 {"reply_to_message_id",
                  Json(msg.reply_to_message_id)},
                 {"text", Json(text0)}}),
            15);
        const Json* handled =
            r.ok ? r.data.find("handled") : nullptr;
        if (handled && handled->asBool()) {
            CommandContext ctx;
            ctx.message = msg;
            ctx.command = "chat";
            const Json* sent = r.data.find("sent");
            if (sent && sent->asBool()) {
                const Json* un = r.data.find("username");
                replyHtml(ctx, "Sent to <b>" +
                                   ui_texts::htmlEscape(
                                       un ? un->asString() : "") +
                                   "</b> on Soulseek.");
            } else {
                const Json* e = r.data.find("error");
                replyHtml(ctx,
                          "<b>Could not send that Soulseek "
                          "message.</b>\n" +
                              ui_texts::htmlEscape(
                                  e ? e->asString()
                                    : "unknown error"));
            }
            return;
        }
    }
    // TODO1-D DM plain text: daslui vote submission (Spotify link
    // -> voting chat/thread card) and the AI chatbot, before the
    // start-card fallback.
    if (msg.chat.type == "private" && !text0.empty() &&
        text0.front() != '/') {
        if (auto vc = store_.get("votechat");
            vc && text0.find("open.spotify.com/track/") !=
                      std::string::npos) {
            size_t a = text0.find("open.spotify.com/track/") + 23;
            std::string tid;
            for (size_t i = a; i < text0.size() &&
                               (std::isalnum((unsigned char)text0[i]));
                 ++i)
                tid += text0[i];
            int64_t vchat = 0, vthread = 0;
            size_t colon = vc->find(':');
            try {
                vchat = std::stoll(vc->substr(0, colon));
                if (colon != std::string::npos)
                    vthread = std::stoll(vc->substr(colon + 1));
            } catch (...) {
            }
            if (!tid.empty() && vchat != 0) {
                store_.set("vote:spotify:" + tid, std::to_string(vchat));
                InlineKeyboard kb = {{
                    InlineButton::callback(
                        "Accept", "pl:vote:approve:spotify:" + tid,
                        ButtonStyle::Success),
                    InlineButton::callback(
                        "Decline", "pl:vote:decline:spotify:" + tid,
                        ButtonStyle::Danger),
                }};
                std::string err;
                int64_t sent = tg_.sendMessageHtmlThread(
                    vchat,
                    "Vote: queue this track?\nhttps://open.spotify.com/track/" +
                        tid + "\nRequested by " +
                        ui_texts::htmlEscape(displayName(msg.from)),
                    kb, vthread, &err);
                CommandContext ctx;
                ctx.message = msg;
                ctx.command = "votechat";
                reply(ctx, sent > 0
                               ? "Sent to the voting chat — first "
                                 "voter decides."
                               : "Could not post to the voting chat: " +
                                     err);
                return;
            }
        }
        if (handleChatbotText(msg)) return;
    }
    // TODO1-D plain group text: #notes, keyword filters, addressed
    // chatbot (needs admin/privacy-off for plain text to arrive).
    if ((msg.chat.type == "group" || msg.chat.type == "supergroup") &&
        !text0.empty() && text0.front() != '/') {
        if (handlePlainGroupText(msg)) return;
    }
    // In a DM, any non-command text gets the start card (§2, Tina).
    if (msg.chat.type == "private" &&
        (text0.empty() || text0.front() != '/')) {
        CommandContext ctx;
        ctx.message = msg;
        ctx.command = "start";
        replyKb(ctx, startPmText(msg.from),
                ui_texts::startPmKeyboard(bot_username_, cfg_.updates_url,
                                          cfg_.support_url,
                                          cfg_.source_url));
        return;
    }

    // Inline np/s/l need the chat the user is playing in, and an
    // inline_query carries no chat id — so the core remembers the
    // user's most recent group chat (last_chat:<user>, §13). Only
    // recorded for group/supergroup activity, and only written when
    // the value changes.
    if (msg.chat.type == "group" || msg.chat.type == "supergroup")
        noteLastChat(msg.from.id, msg.chat.id);

    // Reply-keyboard button taps in a group/supergroup (§14, §B.1;
    // gap G1): the persistent keyboard sends its label as plain
    // text. In a DM the same tap returns the start card; in a group
    // the tap now runs the claimed action instead of being silently
    // dropped. Music returns the start card (the music hub, same
    // card the DM path sends for it), Global Search opens the search
    // prompt, Settings opens the group settings panel (admin-gated
    // inside onSettings, with an honest denial for non-admins),
    // About returns the about card. Any other plain text still
    // falls through to the silent drop below, exactly as before.
    // (DM non-command text already returned above, so anything
    // reaching here is a group/supergroup message.)
    if (!text0.empty() && text0.front() != '/') {
        std::string label = trim(text0);
        if (label == "Music" || label == "Global Search" ||
            label == "Settings" || label == "About") {
            CommandContext ctx;
            ctx.message = msg;
            if (label == "Music") {
                ctx.command = "start";
                replyKb(ctx, startPmText(msg.from),
                        ui_texts::startPmKeyboard(
                            bot_username_, cfg_.updates_url,
                            cfg_.support_url, cfg_.source_url));
            } else if (label == "Global Search") {
                ctx.command = "search";
                onSearch(ctx);
            } else if (label == "Settings") {
                ctx.command = "settings";
                onSettings(ctx);
            } else {
                ctx.command = "about";
                onAbout(ctx);
            }
            return;
        }
    }

    // Parse "/cmd@bot args" (NoxBeats parse_command): @bot must be us.
    std::string text = msg.text;
    if (text.empty() || text.front() != '/') return;
    std::string rest = text.substr(1);
    size_t space = rest.find(' ');
    std::string head = space == std::string::npos ? rest : rest.substr(0, space);
    std::string args =
        space == std::string::npos ? "" : trim(rest.substr(space + 1));
    if (auto at = head.find('@'); at != std::string::npos) {
        std::string target = lowerStr(head.substr(at + 1));
        if (!bot_username_.empty() && target != lowerStr(bot_username_))
            return;  // addressed to another bot
        head = head.substr(0, at);
    }
    std::string cmd = lowerStr(head);
    if (cmd.empty()) return;

    CommandContext ctx{msg, cmd, args, false};
    ctx.receipt_us = receipt_us;
    // c-commands run the same handler against the linked channel.
    if (auto ch = channel_cmds_.find(cmd); ch != channel_cmds_.end()) {
        ctx.command = ch->second.first;
        ctx.via_channel = true;
    } else if (auto al = aliases_.find(cmd); al != aliases_.end()) {
        ctx.command = al->second;
        // s-alias: same handler, success message suppressed.
        ctx.silent_success = silent_aliases_.count(cmd) > 0;
    }

    // Served chats/users (port group A item 7 — Yukki stats.go
    // ServedChats/ServedUsers, recorded on served interactions in
    // start.go/ping.go/helpers.go): every dispatched command marks
    // its chat and user as served, not only /start. Private chats
    // count as users, group/supergroup/channel as chats.
    if (msg.chat.type == "private") {
        if (msg.from.id != 0)
            store_.sadd("users", std::to_string(msg.from.id));
    } else {
        store_.sadd("chats", std::to_string(msg.chat.id));
        if (msg.from.id != 0)
            store_.sadd("users", std::to_string(msg.from.id));
    }
    if (!chatAllowed(msg.chat.id)) {
        reply(ctx, "This chat is not allowed to use Parlay.");
        return;
    }
    if (!checkRateLimit(ctx)) return;

    bool known_wrong_scope = false;
    Scope known_scope = Scope::Any;
    for (const auto& r : routes_) {
        if (std::find(r.cmds.begin(), r.cmds.end(), ctx.command) ==
            r.cmds.end())
            continue;
        // All commands everywhere (user order 2026-12-11): no
        // DM-only or group-only scopes. Every registered command
        // dispatches in DM and group alike; handlers that need a
        // voice chat answer honestly at that point, never silent,
        // never a DM-pointer refusal. r.scope is kept as metadata
        // for help text only.
        (void)known_wrong_scope;
        (void)known_scope;
        // Perm gates fail silently (NoxBeats dispatch_message).
        if (r.perm == Perm::Sudo && !isSudo(msg.from.id)) return;
        if (r.perm == Perm::Owner && !isOwner(msg.from.id)) return;
        // Blacklisted users are refused on Everyone commands (except
        // /start and /listsudo). The owner is exempt: a blacklisted
        // owner still runs Everyone commands (telegram-music-bot-rust
        // ADMIN_ID ban checks return false for the owner).
        if (r.perm == Perm::Everyone && ctx.command != "start" &&
            ctx.command != "listsudo" && ctx.command != "sudolist" &&
            !isOwner(msg.from.id) && isBlUser(msg.from.id))
            return;
        // Blacklisted chat: leave.
        if (isBlChat(msg.chat.id)) {
            std::cout << "[cmd] chat " << msg.chat.id
                      << " is blacklisted, leaving\n";
            tg_.leaveChat(msg.chat.id);
            return;
        }
        // Maintenance: only sudo passes.
        if (maintenanceOn() && !isSudo(msg.from.id)) {
            auto reason = store_.get("maint_reason");
            std::string text = ui_texts::fmt(ui_texts::kMaintUser, {{"reason", ""}});
            if (reason && !reason->empty())
                text += "\n" +
                        ui_texts::fmt(ui_texts::kMaintReasonLine,
                                      {{"reason", ui_texts::htmlEscape(
                                                      *reason)}});
            replyHtml(ctx, text);
            return;
        }
        {
            std::lock_guard<std::mutex> lk(log_mu_);
            recent_log_.push_back("/" + ctx.command + " chat=" +
                                  std::to_string(msg.chat.id) + " user=" +
                                  std::to_string(msg.from.id));
            if (recent_log_.size() > 100) recent_log_.erase(recent_log_.begin());
        }
        std::cout << "[cmd] /" << ctx.command << " chat=" << msg.chat.id
                  << " user=" << msg.from.id << " args=" << ctx.args << "\n";
        try {
            r.fn(ctx);
        } catch (const std::exception& e) {
            std::cerr << "[cmd] handler /" << ctx.command
                      << " threw: " << e.what() << "\n";
            reply(ctx, "Something went wrong handling that command.");
        }
        // Clean mode: the command message goes too (Everyone commands).
        if (r.perm == Perm::Everyone) {
            int mins = settingsFor(msg.chat.id).clean_delay_min;
            if (mins > 0)
                scheduleDelete(msg.chat.id, msg.message_id, mins);
        }
        return;  // first match wins
    }
    if (known_wrong_scope) {
        std::string cmd = "/" + ctx.command;
        if (known_scope == Scope::Group) {
            replyHtml(ctx,
                      "<b>" + ui_texts::htmlEscape(cmd) +
                          " works in a group voice chat.</b>\n"
                          "\n"
                          "Add me to a group, start a voice chat there, "
                          "then run <code>" +
                          ui_texts::htmlEscape(cmd) +
                          "</code> in that group. The assistant joins "
                          "the call and plays.\n"
                          "\n"
                          "Here in DM, try /room for a shared listening "
                          "room, or /help for everything else.");
        } else {
            replyHtml(ctx,
                      "<b>" + ui_texts::htmlEscape(cmd) +
                          " works in DM.</b>\n"
                          "\n"
                          "Open a private chat with me and run it "
                          "there.");
        }
        return;
    }
    // Unknown command: the refined §3 reply (row C92) — the command
    // doesn't exist, use /help. Never silent, never a crash. The
    // typed command is user input: escape it so a '<' in it cannot
    // become a tag the Rich validator rejects.
    replyHtml(ctx, ui_texts::fmt(ui_texts::kUnknownCommand,
                                 {{"command", ui_texts::htmlEscape(
                                                 "/" + ctx.command)}}));
}

// --- permissions -----------------------------------------------------------
bool Dispatcher::chatAllowed(int64_t chat_id) const {
    if (cfg_.block_chats.count(chat_id)) return false;
    if (!cfg_.allow_chats.empty() && !cfg_.allow_chats.count(chat_id))
        return false;
    return true;
}

bool Dispatcher::isSudo(int64_t user_id) const {
    if (isOwner(user_id)) return true;
    return store_.sismember("sudoers", std::to_string(user_id));
}

bool Dispatcher::isBlUser(int64_t user_id) const {
    return store_.sismember("bl_users", std::to_string(user_id));
}

bool Dispatcher::isBlChat(int64_t chat_id) const {
    return store_.sismember("bl_chats", std::to_string(chat_id));
}

bool Dispatcher::maintenanceOn() const {
    auto v = store_.get("maintenance");
    return v && *v == "1";
}

std::vector<int64_t> Dispatcher::cachedAdmins(int64_t chat_id, bool reload) {
    std::string key = "admins:" + std::to_string(chat_id);
    if (!reload) {
        auto cached = store_.cacheGet(key);
        if (cached) {
            std::vector<int64_t> out;
            std::stringstream ss(*cached);
            std::string item;
            while (std::getline(ss, item, ',')) {
                try {
                    out.push_back(std::stoll(item));
                } catch (...) {
                }
            }
            return out;
        }
    }
    auto admins = tg_.getChatAdministrators(chat_id);
    std::string joined;
    for (size_t i = 0; i < admins.size(); ++i) {
        if (i) joined += ",";
        joined += std::to_string(admins[i]);
    }
    store_.cacheSet(key, joined, 600);  // 10 min TTL (NoxBeats admincache)
    return admins;
}

bool Dispatcher::isChatAdmin(int64_t chat_id, int64_t user_id) {
    if (isOwner(user_id)) return true;
    auto admins = cachedAdmins(chat_id);
    if (std::find(admins.begin(), admins.end(), user_id) != admins.end())
        return true;
    // Live fallback (NoxBeats is_admin): getChatMember status.
    std::string status = tg_.getChatMemberStatus(chat_id, user_id);
    return status == "creator" || status == "administrator";
}

bool Dispatcher::adminCheck(const CommandContext& ctx) {
    if (isPrivate(ctx)) return true;
    if (isSudo(ctx.message.from.id) ||
        isChatAdmin(ctx.message.chat.id, ctx.message.from.id))
        return true;
    replyHtml(ctx, ui_texts::kDenyAdmin);
    return false;
}

bool Dispatcher::canManageVc(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    int64_t user = ctx.message.from.id;
    if (isSudo(user)) return true;
    int mode = settingsFor(chat).admin_mode;
    if (mode == 2) return true;  // everyone
    if (isChatAdmin(chat, user)) return true;
    if (mode == 0 && isAuthUser(chat, user)) return true;
    replyHtml(ctx, ui_texts::kDenyAdminOrAuth);
    return false;
}

bool Dispatcher::playAllowed(const CommandContext& ctx, bool force) {
    int64_t chat = vcTarget(ctx);
    bool admin_only = settingsFor(chat).play_mode == "admins";
    if (!admin_only && !force) return true;
    int64_t user = ctx.message.from.id;
    if (isSudo(user) || isChatAdmin(chat, user) || isAuthUser(chat, user))
        return true;
    replyHtml(ctx, ui_texts::kGuardPlayAdmin);
    return false;
}

// Token-bucket gate: one token from the chat bucket AND the user
// bucket. A denial answers honestly with the limiter's reason string
// (including the retry-after) instead of dropping the command
// silently — the old 1 cmd/sec silent drop (dispatcher.cpp:911) is
// gone. The decision takes nothing on a denial, so a denied user is
// not charged for the attempt.
bool Dispatcher::checkRateLimit(const CommandContext& ctx) {
    RateLimitDecision d =
        limiter_.tryAcquire(ctx.message.chat.id, ctx.message.from.id);
    if (d.allowed) return true;
    std::string reason = d.reason.empty()
                             ? "Rate limit exceeded, try again shortly."
                             : d.reason;
    reply(ctx, reason);
    noteRateDenial(ctx);  // TODO1-D anti-spam escalation
    return false;
}


// --- chat settings (Q7 rewire) ------------------------------------------------
// The backend's bbolt store is the single home for the 15
// chat.settings keys; the core keeps only an in-memory cache, never
// a second copy in state.json.
namespace {

// Locked defaults, as the backend's DefaultChatSettings (Go) renders
// them. Used when the backend is down and no snapshot is cached.
ui_texts::ChatSettings defaultChatSettings() {
    return ui_texts::ChatSettings{};
}

// Parse a backend "settings" object (all 15 keys) into the panel
// snapshot. Unknown/absent keys keep the locked defaults; the
// backend validator is the authority on ranges, so no second
// validation happens here.
ui_texts::ChatSettings parseSettingsJson(const Json& settings) {
    ui_texts::ChatSettings s;
    const Json* v = nullptr;
    if ((v = settings.find("admin_mode")) != nullptr)
        s.admin_mode = static_cast<int>(v->asInt(s.admin_mode));
    if ((v = settings.find("play_mode")) != nullptr && v->isString())
        s.play_mode = v->asString();
    if ((v = settings.find("cmd_delete")) != nullptr)
        s.cmd_delete = v->asBool(s.cmd_delete);
    if ((v = settings.find("clean_delay_min")) != nullptr)
        s.clean_delay_min = static_cast<int>(v->asInt(s.clean_delay_min));
    if ((v = settings.find("thumbnails")) != nullptr)
        s.thumbnails = v->asBool(s.thumbnails);
    if ((v = settings.find("autoplay")) != nullptr)
        s.autoplay = v->asBool(s.autoplay);
    if ((v = settings.find("autoplay_lang")) != nullptr && v->isString())
        s.autoplay_lang = v->asString();
    if ((v = settings.find("autoplay_mood")) != nullptr && v->isString())
        s.autoplay_mood = v->asString();
    if ((v = settings.find("silent_mode")) != nullptr)
        s.silent = v->asBool(s.silent);
    if ((v = settings.find("auto_delete")) != nullptr)
        s.auto_delete = v->asBool(s.auto_delete);
    if ((v = settings.find("auto_delete_min")) != nullptr)
        s.auto_delete_min =
            static_cast<int>(v->asInt(s.auto_delete_min));
    if ((v = settings.find("language")) != nullptr && v->isString())
        s.language = v->asString();
    if ((v = settings.find("paginate_purge_old")) != nullptr)
        s.paginate_purge_old = v->asBool(s.paginate_purge_old);
    if ((v = settings.find("chat_music_download")) != nullptr)
        s.chat_music_download = v->asBool(s.chat_music_download);
    if ((v = settings.find("transport")) != nullptr && v->isString())
        s.transport = v->asString();
    if ((v = settings.find("autoplay_source")) != nullptr && v->isString())
        s.autoplay_source = v->asString();
    if ((v = settings.find("hourly_picks")) != nullptr)
        s.hourly_picks = v->asBool(s.hourly_picks);
    return s;
}

// Patch one key of a cached snapshot from a set value (the fallback
// when the backend's set response carries no settings object).
void applySettingKey(ui_texts::ChatSettings& s, const std::string& key,
                     const Json& value) {
    if (key == "admin_mode") s.admin_mode = static_cast<int>(value.asInt(s.admin_mode));
    else if (key == "play_mode" && value.isString()) s.play_mode = value.asString();
    else if (key == "cmd_delete") s.cmd_delete = value.asBool(s.cmd_delete);
    else if (key == "clean_delay_min") s.clean_delay_min = static_cast<int>(value.asInt(s.clean_delay_min));
    else if (key == "thumbnails") s.thumbnails = value.asBool(s.thumbnails);
    else if (key == "autoplay") s.autoplay = value.asBool(s.autoplay);
    else if (key == "autoplay_lang" && value.isString()) s.autoplay_lang = value.asString();
    else if (key == "autoplay_mood" && value.isString()) s.autoplay_mood = value.asString();
    else if (key == "silent_mode") s.silent = value.asBool(s.silent);
    else if (key == "auto_delete") s.auto_delete = value.asBool(s.auto_delete);
    else if (key == "auto_delete_min") s.auto_delete_min = static_cast<int>(value.asInt(s.auto_delete_min));
    else if (key == "language" && value.isString()) s.language = value.asString();
    else if (key == "paginate_purge_old") s.paginate_purge_old = value.asBool(s.paginate_purge_old);
    else if (key == "chat_music_download") s.chat_music_download = value.asBool(s.chat_music_download);
    else if (key == "transport" && value.isString()) s.transport = value.asString();
    else if (key == "autoplay_source" && value.isString()) s.autoplay_source = value.asString();
    else if (key == "hourly_picks") s.hourly_picks = value.asBool(s.hourly_picks);
    // clean_mode has no field: it is derived from clean_delay_min > 0.
}

// Parse one quality.get Opus values object (effective or library)
// into QualityValues. Absent/wrong-typed fields keep the locked
// defaults; the backend validator is the authority on ranges.
ui_texts::QualityValues parseQualityValues(const Json& o) {
    ui_texts::QualityValues v;
    const Json* f = nullptr;
    if ((f = o.find("bitrate_bps")) != nullptr)
        v.bitrate_bps = static_cast<int>(f->asInt(v.bitrate_bps));
    if ((f = o.find("frame_ms")) != nullptr)
        v.frame_ms = static_cast<int>(f->asInt(v.frame_ms));
    if ((f = o.find("complexity")) != nullptr)
        v.complexity = static_cast<int>(f->asInt(v.complexity));
    if ((f = o.find("vbr")) != nullptr) v.vbr = f->asBool(v.vbr);
    if ((f = o.find("fec")) != nullptr) v.fec = f->asBool(v.fec);
    if ((f = o.find("dtx")) != nullptr) v.dtx = f->asBool(v.dtx);
    if ((f = o.find("max_playback_rate_hz")) != nullptr)
        v.max_playback_rate_hz =
            static_cast<int>(f->asInt(v.max_playback_rate_hz));
    return v;
}

// Appended to status replies when the settings snapshot is served
// from cache/defaults because the backend is down (Q7 fallback):
// the "current" value shown may not be the chat's stored value.
const char* kSettingsDegradedSuffix =
    " (settings unreachable — showing defaults)";

}  // namespace

ui_texts::ChatSettings Dispatcher::settingsFor(int64_t chat_id) {
    using namespace std::chrono;
    auto now = steady_clock::now();
    {
        std::lock_guard<std::mutex> lk(settings_mu_);
        auto it = settings_cache_.find(chat_id);
        if (it != settings_cache_.end()) {
            auto ttl = it->second.live ? seconds(60) : seconds(5);
            if (now - it->second.fetched_at < ttl)
                return it->second.settings;
        }
    }
    // Cache miss / stale: one UDS GET (chat.settings get-all).
    IpcResult r = ipc_.get("/v1/chat/settings?chat_id=" +
                               std::to_string(chat_id),
                           10);
    std::lock_guard<std::mutex> lk(settings_mu_);
    if (r.ok) {
        const Json* settings = r.data.find("settings");
        ui_texts::ChatSettings s =
            settings ? parseSettingsJson(*settings) : defaultChatSettings();
        settings_cache_[chat_id] = SettingsCacheEntry{s, now, true};
        return s;
    }
    // Backend down (fallback semantics, Q7 blocker (d)): keep serving
    // the last snapshot when there is one (stale but best-known),
    // else the locked defaults — never a second copy in state.json.
    // The 5 s TTL above re-probes soon. Gates fail OPEN on the
    // defaults (play_mode "everyone", admin_mode 0) while the backend
    // is down; that policy is flagged for the user in
    // phase6/worker-c-parity.md — a fail-closed gate is a one-line
    // change at the playAllowed/canManageVc call sites.
    std::cerr << "[settings] chat.settings fetch failed for chat "
              << chat_id << " (" << r.describe()
              << "); serving cached/default settings\n";
    auto it = settings_cache_.find(chat_id);
    if (it != settings_cache_.end()) {
        it->second.live = false;
        it->second.fetched_at = now;
        return it->second.settings;
    }
    ui_texts::ChatSettings def = defaultChatSettings();
    settings_cache_[chat_id] = SettingsCacheEntry{def, now, false};
    return def;
}

bool Dispatcher::settingsLive(int64_t chat_id) {
    using namespace std::chrono;
    std::lock_guard<std::mutex> lk(settings_mu_);
    auto it = settings_cache_.find(chat_id);
    if (it == settings_cache_.end() || !it->second.live) return false;
    return steady_clock::now() - it->second.fetched_at < seconds(60);
}

bool Dispatcher::setSetting(int64_t chat_id, const std::string& key,
                            const Json& value) {
    Json body = Json::objectOf({
        {"chat_id", Json(chat_id)},
        {"key", Json(key)},
        {"value", value},
    });
    IpcResult r = ipc_.post("chat.settings", body, 10);
    if (!r.ok) {
        std::cerr << "[settings] chat.settings set " << key << " for chat "
                  << chat_id << " failed (" << r.describe() << ")\n";
        return false;
    }
    // Write-through: the cache matches the backend for this key. The
    // set response carries the updated settings object; prefer it
    // (it also carries the backend's clean_mode / clean_delay_min
    // sync), else patch the one key locally.
    std::lock_guard<std::mutex> lk(settings_mu_);
    const Json* settings = r.data.find("settings");
    if (settings) {
        ui_texts::ChatSettings s = parseSettingsJson(*settings);
        settings_cache_[chat_id] =
            SettingsCacheEntry{s, std::chrono::steady_clock::now(), true};
        return true;
    }
    auto it = settings_cache_.find(chat_id);
    if (it != settings_cache_.end()) {
        applySettingKey(it->second.settings, key, value);
        it->second.fetched_at = std::chrono::steady_clock::now();
        it->second.live = true;
    }
    return true;
}

// --- Opus quality (quality.get surface, 2026-11-05) ---------------------
// One UDS read; no caching: the card must show the values in force
// now (a set just landed, or another admin changed them). The
// backend resolves the precedence (store > config > profile >
// default); the core never recomputes it.
bool Dispatcher::fetchQuality(int64_t chat_id,
                              ui_texts::QualityInfo& out) {
    Json body = Json::objectOf({{"chat_id", Json(chat_id)}});
    IpcResult r = ipc_.post("quality.get", body, 10);
    if (!r.ok) {
        std::cerr << "[quality] quality.get failed for chat " << chat_id
                  << " (" << r.describe() << ")\n";
        return false;
    }
    const Json* eff = r.data.find("effective");
    if (eff == nullptr || !eff->isObject()) {
        std::cerr << "[quality] quality.get for chat " << chat_id
                  << " has no effective object\n";
        return false;
    }
    out = ui_texts::QualityInfo{};
    out.effective = parseQualityValues(*eff);
    const Json* lib = r.data.find("library");
    if (lib != nullptr && lib->isObject())
        out.library = parseQualityValues(*lib);
    else
        out.library = out.effective;
    static const char* kFields[] = {"bitrate_bps", "frame_ms",
                                    "complexity", "vbr", "fec", "dtx",
                                    "dsp_enabled"};
    const Json* sources = r.data.find("sources");
    if (sources != nullptr && sources->isObject()) {
        for (const char* f : kFields) {
            const Json* v = sources->find(f);
            if (v != nullptr && v->isString())
                out.sources[f] = v->asString();
        }
    }
    const Json* dsp = r.data.find("dsp_enabled");
    if (dsp != nullptr) out.dsp_enabled = dsp->asBool(true);
    const Json* active = r.data.find("active_call");
    if (active != nullptr) out.active_call = active->asBool(false);
    const Json* applies = r.data.find("applies_on");
    if (applies != nullptr && applies->isString())
        out.applies_on = applies->asString();
    return true;
}

// Edit the tapped message to the quality sub-screen. Answers
// nothing: the caller answers the callback query exactly once
// before calling this. On a backend failure the screen is the
// honest load-failure text with a Back button — never a silent
// no-op, never a dead end.
bool Dispatcher::applyQualityLive(int64_t chat_id) {
    if (!callActive(chat_id)) return true;
    CommandContext fake;
    fake.message.chat.id = chat_id;
    IpcResult r = vcCall(fake, "quality_live",
                         Json::objectOf({{"chat_id", Json(chat_id)}}));
    if (!r.ok)
        std::cerr << "[quality] live apply failed in chat " << chat_id
                  << ": " << r.error_message << "\n";
    return r.ok;
}

void Dispatcher::renderQualityScreen(const TgCallbackQuery& cq,
                                     int from_page) {
    ui_texts::QualityInfo q;
    if (!fetchQuality(cq.chat_id, q)) {
        editCbCard(cq, ui_texts::kQualityLoadFailed,
                   ui_texts::qualityBackKeyboard(from_page));
        return;
    }
    auto card = rich_ui::qualityCard(
        q, ui_texts::settingsQualityKeyboard(q, from_page),
        ui_texts::qualityCardText(q));
    if (card.ok) {
        std::string err;
        if (tg_.editRichMessage(cq.chat_id, cq.message_id,
                                card.message, card.keyboard, &err))
            return;
    }
    editCbCard(cq, ui_texts::qualityCardText(q),
               ui_texts::settingsQualityKeyboard(q, from_page));
}

// --- per-chat runtime fields (NOT settings) ------------------------------
// Core-voice session + routing state with no backend home. Reads fall
// back to the legacy "chat:" hash once (pre-rewire values survive the
// upgrade); writes go to "chatrt:" only.
std::string Dispatcher::chatRtField(int64_t chat_id,
                                    const std::string& field,
                                    const std::string& def) const {
    auto v = store_.hget("chatrt:" + std::to_string(chat_id), field);
    if (v) return *v;
    auto legacy = store_.hget("chat:" + std::to_string(chat_id), field);
    return legacy ? *legacy : def;
}

void Dispatcher::setChatRtField(int64_t chat_id, const std::string& field,
                                const std::string& value) {
    store_.hset("chatrt:" + std::to_string(chat_id), field, value);
}

int Dispatcher::chatRtIntField(int64_t chat_id, const std::string& field,
                               int def) const {
    std::string v = chatRtField(chat_id, field, "");
    if (v.empty()) return def;
    try {
        return std::stoi(v);
    } catch (...) {
        return def;
    }
}

double Dispatcher::chatRtSpeedField(int64_t chat_id) const {
    std::string v = chatRtField(chat_id, "speed", "");
    if (v.empty()) return 1.0;
    char* end = nullptr;
    double s = std::strtod(v.c_str(), &end);
    if (end == v.c_str() || *end != '\0' || !std::isfinite(s) ||
        s < 0.5 || s > 4.0)
        return 1.0;
    return s;
}



bool Dispatcher::isAuthUser(int64_t chat_id, int64_t user_id) const {
    return store_.sismember("auth:" + std::to_string(chat_id),
                            std::to_string(user_id));
}

int64_t Dispatcher::vcTarget(const CommandContext& ctx) const {
    if (!ctx.via_channel) return ctx.message.chat.id;
    std::string v = chatRtField(ctx.message.chat.id, "cplay", "0");
    try {
        int64_t ch = std::stoll(v);
        return ch != 0 ? ch : ctx.message.chat.id;
    } catch (...) {
        return ctx.message.chat.id;
    }
}

// --- replies / IPC helpers -------------------------------------------------
// Rich Message send over the TDLib bot session. The default
// TelegramSender implementation reports "not supported" so other
// implementations keep compiling; TdLibTelegramSender (below)
// implements it for real. Kept on the interface so the dispatcher
// can send built RichMessages through tg_ without downcasting.
int64_t TelegramSender::sendRichMessage(int64_t chat_id,
                                        const rich::RichMessage& msg,
                                        const InlineKeyboard& kb,
                                        int64_t reply_to,
                                        std::string* error_out,
                                        const std::string& classic_fallback) {
    (void)msg;
    // Non-production senders (test fakes) record the classic
    // equivalent; the production sender overrides with the rich path.
    if (!classic_fallback.empty())
        return sendMessageHtml(chat_id, classic_fallback, kb, reply_to,
                               error_out);
    if (error_out)
        *error_out = "rich messages are not supported by this sender";
    return -1;
}

int64_t Dispatcher::reply(const CommandContext& ctx, const std::string& text) {
    std::string err;
    int64_t id = tg_.sendMessageId(ctx.message.chat.id, text,
                                   ctx.message.message_id, &err);
    if (id < 0) {
        reportOwnerError("reply (plain text)", ctx.message.chat.id, err);
        return -1;
    }
    int mins = settingsFor(ctx.message.chat.id).clean_delay_min;
    if (mins > 0) scheduleDelete(ctx.message.chat.id, id, mins);
    return id;
}

namespace {
// Clean error card parts shared by replyError (fresh reply) and
// editPlayStatusError (edit the /play emoji ack in place).
void errorCardParts(const IpcResult& r, std::string& title,
                    std::string& reason) {
    // Clean user-facing card; raw engine text lives in Details.
    std::string msg = r.error_message;
    std::transform(msg.begin(), msg.end(), msg.begin(),
                   [](unsigned char c) { return std::tolower(c); });
    title = "Something went wrong";
    reason = "That did not work just now. Try again in a moment.";
    if (msg.find("resolve") != std::string::npos ||
        msg.find("youtube") != std::string::npos ||
        msg.find("metadata only") != std::string::npos ||
        msg.find("no verified audio") != std::string::npos ||
        msg.find("not playable") != std::string::npos) {
        title = "Could not play that";
        reason =
            "I could not get a playable stream for that track. "
            "Try another song, or send a direct link.";
    } else if (msg.find("not in call") != std::string::npos ||
               msg.find("no active") != std::string::npos ||
               msg.find("nothing playing") != std::string::npos) {
        title = "Nothing playing";
        reason = "Start a voice chat and send /play <song> first.";
    } else if (msg.find("deadline") != std::string::npos ||
               msg.find("timed out") != std::string::npos ||
               msg.find("timeout") != std::string::npos) {
        title = "Taking too long";
        reason = "That took too long to start. Try /play again.";
    } else if (msg.find("unavailable") != std::string::npos ||
               msg.find("not configured") != std::string::npos) {
        title = "Not available";
        reason = "That source is not available right now. "
                 "Try another song or source.";
    }
}
}  // namespace

void Dispatcher::replyError(const CommandContext& ctx, const IpcResult& r) {
    std::string title, reason;
    errorCardParts(r, title, reason);
    std::string classic = "<b>" + title + "</b>\n\n" + reason;
    replyRich(ctx, rich_ui::errorCard(title, reason, "", classic));
}

bool Dispatcher::editPlayStatusError(int64_t chat, int64_t status_id,
                                     const IpcResult& r) {
    last_voice_error_[chat] = {r.error_message,
                               (int64_t)std::time(nullptr)};
    std::string title, reason;
    errorCardParts(r, title, reason);
    std::string classic = "<b>" + title + "</b>\n\n" + reason;
    rich_ui::RichCard card = rich_ui::errorCard(
        title, reason, "Code: " + r.error_code + "\n" + r.error_message,
        classic);
    if (card.ok) {
        std::string err;
        if (tg_.editRichMessage(chat, status_id, card.message,
                                card.keyboard, &err)) {
            clearPlayStatus(chat, status_id);
            return true;
        }
    }
    if (editPlayStatus(chat, status_id, classic, InlineKeyboard{},
                       true)) {
        clearPlayStatus(chat, status_id);
        return true;
    }
    return false;
}

// --- Phase 9 reply helpers (Rich Messages + keyboards) ------------------
int64_t Dispatcher::replyHtml(const CommandContext& ctx,
                              const std::string& text) {
    std::string err;
    int64_t id = tg_.sendMessageHtml(ctx.message.chat.id, text,
                                     InlineKeyboard{}, ctx.message.message_id,
                                     &err);
    if (id < 0) {
        reportOwnerError("replyHtml", ctx.message.chat.id, err);
        return -1;
    }
    int mins = settingsFor(ctx.message.chat.id).clean_delay_min;
    if (mins > 0) scheduleDelete(ctx.message.chat.id, id, mins);
    return id;
}

int64_t Dispatcher::replyKb(const CommandContext& ctx, const std::string& text,
                            const InlineKeyboard& kb) {
    std::string err;
    int64_t id = tg_.sendMessageHtml(ctx.message.chat.id, text,
                                     kb,
                                     ctx.message.message_id, &err);
    if (id < 0) {
        reportOwnerError("replyKb", ctx.message.chat.id, err);
        return -1;
    }
    int mins = settingsFor(ctx.message.chat.id).clean_delay_min;
    if (mins > 0) scheduleDelete(ctx.message.chat.id, id, mins);
    return id;
}

int64_t Dispatcher::replyRich(const CommandContext& ctx,
                              const rich_ui::RichCard& card) {
    if (!card.ok) {
        std::cerr << "[rich] card build failed (" << card.error
                  << "); sending classic equivalent\n";
        return replyKb(ctx, card.classic_html, card.keyboard);
    }
    std::string err;
    int64_t id = tg_.sendRichMessage(ctx.message.chat.id, card.message,
                                     card.keyboard, ctx.message.message_id,
                                     &err, card.classic_html);
    if (id < 0) {
        reportOwnerError("replyRich", ctx.message.chat.id, err);
        return -1;
    }
    int mins = settingsFor(ctx.message.chat.id).clean_delay_min;
    if (mins > 0) scheduleDelete(ctx.message.chat.id, id, mins);
    return id;
}

int64_t Dispatcher::replyReplyKb(const CommandContext& ctx,
                                 const std::string& text,
                                 const ReplyKeyboard& kb, bool remove_kb) {
    std::string err;
    int64_t id = remove_kb
                     ? tg_.sendMessageRemoveKb(ctx.message.chat.id, text,
                                               ctx.message.message_id, &err)
                     : tg_.sendMessageReplyKb(ctx.message.chat.id, text, kb,
                                              ctx.message.message_id, &err);
    if (id < 0) {
        reportOwnerError("replyReplyKb", ctx.message.chat.id, err);
        return -1;
    }
    int mins = settingsFor(ctx.message.chat.id).clean_delay_min;
    if (mins > 0) scheduleDelete(ctx.message.chat.id, id, mins);
    return id;
}

int64_t Dispatcher::replyPhoto(const CommandContext& ctx,
                               const std::string& photo,
                               const std::string& caption,
                               const InlineKeyboard& kb, bool report) {
    std::string err;
    int64_t id = tg_.sendPhoto(ctx.message.chat.id, photo, caption, kb,
                               &err);
    if (id < 0) {
        if (report) reportOwnerError("replyPhoto", ctx.message.chat.id, err);
        return -1;
    }
    int mins = settingsFor(ctx.message.chat.id).clean_delay_min;
    if (mins > 0) scheduleDelete(ctx.message.chat.id, id, mins);
    return id;
}

// Every engine/send failure is reported to the owner: one Rich
// Message DM (works from any chat, including groups) plus the same
// line on stderr. The notifying_owner_ guard makes a failure to
// notify log-only — it can never trigger another notification.
void Dispatcher::reportOwnerError(const std::string& action, int64_t chat_id,
                                  const std::string& error) {
    std::string detail = error.empty() ? "(no error detail)" : error;
    std::cerr << "[tg] " << action << " failed in chat " << chat_id << ": "
              << detail << "\n";
    if (cfg_.owner_id == 0 || notifying_owner_) return;
    notifying_owner_ = true;
    std::string text = ui_texts::fmt(
        ui_texts::kOwnerErrorReport,
        {{"action", ui_texts::htmlEscape(action)},
         {"chat", std::to_string(chat_id)},
         {"error", ui_texts::htmlEscape(detail)}});
    std::string err;
    tg_.sendMessageHtml(cfg_.owner_id, text, InlineKeyboard{}, 0, &err);
    if (!err.empty())
        std::cerr << "[tg] owner error report failed: " << err << "\n";
    notifying_owner_ = false;
}

bool Dispatcher::answerCb(const TgCallbackQuery& cq, const std::string& text,
                          bool alert) {
    std::string err;
    bool ok = tg_.answerCallbackQuery(cq.id, text, alert, 0, &err);
    if (!ok) {
        // A failed answer leaves the tapper's spinner hanging with no
        // toast: log it so a dead button is diagnosable instead of
        // silent. (Root cause found 2026-11-05: the callback query id
        // is int64 in td_api.tl and was read with asString(), so it
        // was always empty; see tdIdString in main.cpp.)
        std::cerr << "[cb] answerCallbackQuery failed for " << cq.data
                  << " (id='" << cq.id << "'): " << err << "\n";
    }
    return ok;
}

bool Dispatcher::editCard(int64_t chat_id, int64_t message_id,
                          bool is_photo, const std::string& text,
                          const InlineKeyboard& kb, std::string* err_out) {
    // Photo/text-agnostic card edit (queue-port Tier 3, item 20 —
    // Parvati card_edit / NoxBeats edit_common): TDLib has separate
    // editMessageText / editMessageCaption calls, so the helper
    // tries the edit matching the recorded card kind first and
    // falls back to the other kind on failure — a card never fails
    // on the wrong edit type. The keyboard is always re-sent:
    // omitting reply_markup strips the buttons.
    std::string err;
    bool ok = false;
    if (is_photo) {
        ok = tg_.editMessageCaption(chat_id, message_id, text, kb,
                                     &err);
        if (!ok) {
            std::string err2;
            ok = tg_.editMessageText(chat_id, message_id, text, kb,
                                     &err2);
            if (ok) err.clear();
            else err = err2;
        }
    } else {
        ok = tg_.editMessageText(chat_id, message_id, text, kb, &err);
        if (!ok) {
            std::string err2;
            ok = tg_.editMessageCaption(chat_id, message_id, text, kb,
                                        &err2);
            if (ok) err.clear();
            else err = err2;
        }
    }
    if (err_out) *err_out = err;
    return ok;
}

bool Dispatcher::editCbCard(const TgCallbackQuery& cq,
                            const std::string& text,
                            const InlineKeyboard& kb) {
    if (!cq.has_message) return false;
    int64_t card_id = 0;
    bool is_photo = false;
    std::string err;
    // The card kind decides the edit method: photo cards carry their
    // text as a caption. The recorded card info is authoritative; when
    // there is none (e.g. a settings panel, which is always text) fall
    // back to editMessageText.
    bool have_card = cardInfo(cq.chat_id, card_id, is_photo) &&
                     card_id == cq.message_id;
    InlineKeyboard markup = kb;
    bool ok = editCard(cq.chat_id, cq.message_id, have_card && is_photo,
                       text, markup, &err);
    if (!ok) {
        // A failed card edit is invisible to the tapper (the toast
        // already fired): log it and DM the owner so a dead button is
        // diagnosable instead of silent.
        std::cerr << "[cb] editCbCard failed in chat " << cq.chat_id
                  << " for " << cq.data << ": " << err << "\n";
        reportOwnerError("editCbCard", cq.chat_id, err);
    }
    return ok;
}

bool Dispatcher::editCbKeyboard(const TgCallbackQuery& cq,
                                const InlineKeyboard& kb) {
    if (!cq.has_message) return false;
    std::string err;
    bool ok = tg_.editMessageReplyMarkup(cq.chat_id, cq.message_id, kb,
                                         &err);
    if (!ok) {
        std::cerr << "[cb] editCbKeyboard failed in chat " << cq.chat_id
                  << " for " << cq.data << ": " << err << "\n";
    }
    return ok;
}

// --- Phase 9 card rendering -------------------------------------------------
std::string Dispatcher::displayName(const TgUser& u) {
    // Full name: first + last (the card showed a broken
    // username-only fragment when only first_name was read).
    std::string name = u.first_name;
    if (!u.last_name.empty()) {
        if (!name.empty()) name += " ";
        name += u.last_name;
    }
    if (name.empty()) name = std::to_string(u.id);
    if (!u.username.empty()) name += " (@" + u.username + ")";
    // Display names come from user-controlled profile data: strip
    // backticks, which render literally in Rich HTML (a name like
    // "`Neil" showed a stray backtick in the card) and carry no
    // meaning in a display name.
    name.erase(std::remove(name.begin(), name.end(), '`'), name.end());
    return name;
}

// Force the jpg thumbnail variant for the hyperlink fallback
// (queue-port Tier 4, item 28 — NoxBeats yt.cpp:68): yt-dlp often
// reports .webp; Telegram only reliably fetches the jpg variant.
// Only i.ytimg.com/vi/<id>/<variant> URLs are rewritten, to
// .../hqdefault.jpg; everything else passes through unchanged. The
// backend applies the same rule before caching
// (thumbs.NormalizeURL); this is the display-side copy for tracks
// whose thumbnail URL never went through ensureThumb.
static std::string normalizeThumbUrl(const std::string& url) {
    std::string scheme;
    for (const char* s : {"https://i.ytimg.com/vi/",
                          "http://i.ytimg.com/vi/"}) {
        if (url.rfind(s, 0) == 0) {
            scheme = s;
            break;
        }
    }
    if (scheme.empty()) return url;
    std::string rest = url.substr(scheme.size());
    size_t slash = rest.find('/');
    if (slash == std::string::npos || slash == 0) return url;
    std::string id = rest.substr(0, slash);
    std::string tail = rest.substr(slash + 1);
    // The variant is the last path segment with no further slash;
    // anything else (a query string, an unexpected shape) is left
    // alone rather than guessed at.
    if (tail.empty() || tail.find('/') != std::string::npos ||
        tail.find('?') != std::string::npos)
        return url;
    return scheme + id + "/hqdefault.jpg";
}

std::string Dispatcher::qualityLine(int64_t chat_id) {
    ui_texts::QualityInfo q;
    if (!fetchQuality(chat_id, q)) return "";
    return std::to_string(q.effective.bitrate_bps / 1000) +
           "k \u00B7 " + std::to_string(q.effective.frame_ms) +
           "ms \u00B7 DSP " + (q.dsp_enabled ? "on" : "off");
}

ui_texts::CardTrack Dispatcher::cardTrack(const Json& track,
                                         const std::string& requester) {
    ui_texts::CardTrack t;
    std::string title =
        track.find("title") ? track.find("title")->asString() : "?";
    t.title = ui_texts::truncUtf8(
        ui_texts::htmlEscape(rich::htmlUnescape(title)), 25);
    t.url = track.find("url") ? track.find("url")->asString() : "";
    int64_t dur =
        track.find("duration_sec") ? track.find("duration_sec")->asInt() : 0;
    t.duration = ui_texts::durationStr(dur);
    t.requester = requester;
    t.artist = track.find("artist")
                   ? ui_texts::htmlEscape(rich::htmlUnescape(
                         track.find("artist")->asString()))
                   : "";
    t.source = track.find("source") ? track.find("source")->asString()
                                    : "";
    std::string id = track.find("id") ? track.find("id")->asString() : "";
    t.token = ui_texts::trackToken(id);
    t.thumb_url =
        track.find("thumbnail") ? normalizeThumbUrl(track.find("thumbnail")->asString()) : "";
    t.from_autoplay = track.find("from_autoplay")
                          ? track.find("from_autoplay")->asBool()
                          : false;
    return t;
}

ui_texts::CardTrack Dispatcher::cardTrack(const Json& track,
                                         int64_t requested_by) {
    // Real display name, never the bare UID (queue card showed
    // 6802929470, 2026-12-12). getUserMention falls back to the
    // id only when TDLib cannot resolve the user.
    std::string name = requested_by != 0
                           ? tg_.getUserMention(requested_by)
                           : "";
    ui_texts::CardTrack t =
        cardTrack(track, ui_texts::htmlEscape(name));
    t.requester_id = requested_by;
    return t;
}

ui_texts::ChatSettings Dispatcher::chatSettings(int64_t chat_id) {
    return settingsFor(chat_id);
}

bool Dispatcher::saveChatSettings(int64_t chat_id,
                                  const ui_texts::ChatSettings& s) {
    // Diffed write-back: only keys that changed vs the fetched
    // snapshot are posted, so a panel toggle is one UDS call and a
    // stale read can never clobber an untouched key. clean_mode has
    // no field of its own: the backend derives it from
    // clean_delay_min > 0, so the delay is posted first and the bool
    // follows when it changed. Stops at the first failed write and
    // returns false — the caller must not claim the save worked.
    ui_texts::ChatSettings cur = settingsFor(chat_id);
    bool ok = true;
    auto postIfChanged = [&](const std::string& key, const Json& value,
                             bool changed) {
        if (!changed || !ok) return;
        if (!setSetting(chat_id, key, value)) ok = false;
    };
    postIfChanged("admin_mode", Json(static_cast<int64_t>(s.admin_mode)),
                  s.admin_mode != cur.admin_mode);
    postIfChanged("play_mode", Json(s.play_mode),
                  s.play_mode != cur.play_mode);
    postIfChanged("cmd_delete", Json(s.cmd_delete),
                  s.cmd_delete != cur.cmd_delete);
    postIfChanged("clean_delay_min",
                  Json(static_cast<int64_t>(s.clean_delay_min)),
                  s.clean_delay_min != cur.clean_delay_min);
    postIfChanged("clean_mode", Json(s.clean_delay_min > 0),
                  (s.clean_delay_min > 0) != (cur.clean_delay_min > 0));
    postIfChanged("thumbnails", Json(s.thumbnails),
                  s.thumbnails != cur.thumbnails);
    postIfChanged("autoplay", Json(s.autoplay), s.autoplay != cur.autoplay);
    postIfChanged("autoplay_lang", Json(s.autoplay_lang),
                  s.autoplay_lang != cur.autoplay_lang);
    postIfChanged("autoplay_mood", Json(s.autoplay_mood),
                  s.autoplay_mood != cur.autoplay_mood);
    postIfChanged("silent_mode", Json(s.silent), s.silent != cur.silent);
    postIfChanged("auto_delete", Json(s.auto_delete),
                  s.auto_delete != cur.auto_delete);
    postIfChanged("auto_delete_min",
                  Json(static_cast<int64_t>(s.auto_delete_min)),
                  s.auto_delete_min != cur.auto_delete_min);
    postIfChanged("language", Json(s.language),
                  s.language != cur.language);
    postIfChanged("paginate_purge_old", Json(s.paginate_purge_old),
                  s.paginate_purge_old != cur.paginate_purge_old);
    postIfChanged("chat_music_download", Json(s.chat_music_download),
                  s.chat_music_download != cur.chat_music_download);
    postIfChanged("transport", Json(s.transport), s.transport != cur.transport);
    postIfChanged("autoplay_source", Json(s.autoplay_source), s.autoplay_source != cur.autoplay_source);
    postIfChanged("hourly_picks", Json(s.hourly_picks), s.hourly_picks != cur.hourly_picks);
    return ok;
}

void Dispatcher::recordCard(int64_t chat_id, int64_t message_id,
                            bool is_photo) {
    store_.set("card:" + std::to_string(chat_id),
               std::string(is_photo ? "photo|" : "text|") +
                   std::to_string(message_id));
}

bool Dispatcher::cardInfo(int64_t chat_id, int64_t& message_id,
                          bool& is_photo) {
    auto v = store_.get("card:" + std::to_string(chat_id));
    if (!v || v->empty()) return false;
    size_t bar = v->find('|');
    if (bar == std::string::npos) return false;
    is_photo = v->substr(0, bar) == "photo";
    try {
        message_id = std::stoll(v->substr(bar + 1));
    } catch (...) {
        return false;
    }
    return message_id != 0;
}

void Dispatcher::recordQueueCard(int64_t chat_id,
                                 const std::string& token,
                                 int64_t message_id,
                                 const std::string& title) {
    if (token.empty() || message_id <= 0) return;
    store_.set("qcard:" + std::to_string(chat_id) + ":" + token,
               std::to_string(message_id) + "|" + title);
}

void Dispatcher::settleQueueCard(int64_t chat_id,
                                 const std::string& token,
                                 const std::string& state) {
    std::string key =
        "qcard:" + std::to_string(chat_id) + ":" + token;
    auto v = store_.get(key);
    if (!v) return;
    store_.del(key);
    size_t bar = v->find('|');
    if (bar == std::string::npos) return;
    int64_t msg = 0;
    try { msg = std::stoll(v->substr(0, bar)); } catch (...) { return; }
    std::string title = v->substr(bar + 1);
    std::string err;
    tg_.editMessageText(chat_id, msg,
                        "<b>" + state + "</b>\n" + title,
                        InlineKeyboard{}, &err);
}

void Dispatcher::settleAllQueueCards(int64_t chat_id,
                                     const std::string& state) {
    std::string prefix = "qcard:" + std::to_string(chat_id) + ":";
    for (const std::string& key : store_.keys(prefix))
        settleQueueCard(chat_id, key.substr(prefix.size()), state);
}

// Report a now-playing card's message id back to the backend
// (queue-port Tier 6, item 32): the backend persists it on the
// room's front track (vc.card), so the id survives a core restart
// and vc.now_playing surfaces it on the track. Fire-and-forget:
// a failed report is a stderr line, never an owner DM and never a
// card failure — the local recordCard entry still covers this
// core's own edits.
void Dispatcher::reportCardId(int64_t chat_id, const std::string& track_id,
                              int64_t message_id) {
    if (track_id.empty() || message_id <= 0) return;
    CommandContext fake;
    fake.message.chat.id = chat_id;
    Json body = Json::objectOf({{"chat_id", Json(chat_id)},
                                {"track_id", Json(track_id)},
                                {"message_id", Json(message_id)}});
    IpcResult r = vcCall(fake, "vc.card", body);
    if (!r.ok)
        std::cerr << "[card] vc.card report failed in chat " << chat_id
                  << " for track " << track_id << ": " << r.describe()
                  << "\n";
}

bool Dispatcher::nowPlayingCardParts(int64_t chat_id, const Json& np,
                                     const std::string& state_line_in,
                                     std::string& text_out,
                                     InlineKeyboard& kb_out,
                                     ui_texts::CardTrack& ct_out,
                                     std::string& state_line_out) {
    const Json* track = np.find("track");
    if (!track || track->isNull()) return false;
    // "Now playing" as a state line duplicates the card's own
    // "<h2>Now Playing</h2>" heading (the card rendered "Now playing"
    // + "Now Playing"). Drop it — and a leading "Now playing\n"
    // prefix when the state carries more (e.g. the muted note). Other
    // states (Paused / Resumed / Skipped) stay: they add information.
    std::string state_line = state_line_in;
    if (state_line == "Now playing") state_line.clear();
    if (state_line.rfind("Now playing\n", 0) == 0)
        state_line = state_line.substr(std::string("Now playing\n").size());
    std::string requester;
    auto rn = store_.get("last_requester_name:" + std::to_string(chat_id));
    requester = rn ? *rn : "";
    ui_texts::CardTrack ct = cardTrack(*track, requester);
    ct.quality_line = qualityLine(chat_id);
    if (auto rid = store_.get("last_requester_id:" +
                              std::to_string(chat_id)))
        try { ct.requester_id = std::stoll(*rid); } catch (...) {}
    int64_t pos = np.find("position_sec") ? np.find("position_sec")->asInt()
                                          : 0;
    int64_t dur =
        track->find("duration_sec") ? track->find("duration_sec")->asInt()
                                    : 0;
    // Thumbnail-as-hyperlink fallback (queue-port Tier 4, item 27 —
    // Tina's zero-cost trick): when no local photo exists for the
    // text card, the title links to the thumbnail URL so Telegram
    // renders the image preview — zero disk I/O, zero upload, zero
    // inputFile. Gated by the chat's thumbnails setting, like the
    // photo path. The photo paths never see the swap: the rich
    // photo card reads ct.url only for its title block, which runs
    // only when a local photo exists, and the sendPhoto caption
    // path is reached only with a non-empty thumb.
    if (thumbnailsOn(chat_id) &&
        effectiveThumb(chat_id, trackThumb(track)).empty() &&
        !ct.thumb_url.empty())
        ct.url = ct.thumb_url;
    bool paused = false;
    if (const Json* p = np.find("paused")) paused = p->asBool();
    if (const Json* p = np.find("is_paused")) paused = p->asBool();
    bool autoplay = true;  // default ON (2026-12-12)
    if (const Json* a = np.find("autoplay")) autoplay = a->asBool();
    if (const Json* a = np.find("autoplay_enabled")) autoplay = a->asBool();
    int loop = 0;
    if (const Json* l = np.find("loop")) loop = static_cast<int>(l->asInt());
    if (const Json* l = np.find("loop_count"))
        loop = static_cast<int>(l->asInt());
    if (loop == 0) loop = chatRtIntField(chat_id, "loop", 0);
    // Up next: the waiting queue's front, else the autoplay note.
    if (const Json* q = np.find("queue"); q && q->size() > 0) {
        const Json& item = q->asArray()[0];
        const Json* qt = item.find("track");
        if (qt && qt->find("title"))
            ct.next_title = ui_texts::htmlEscape(
                rich::htmlUnescape(qt->find("title")->asString()));
    }
    std::string text = ui_texts::nowPlayingText(ct);
    if (!state_line.empty()) text = state_line + "\n\n" + text;
    InlineKeyboard kb = ui_texts::playerKeyboard(
        chat_id, paused, autoplay, loop, ct.token, true, pos, dur,
        settingsFor(chat_id).thumbnails);
    text_out = text;
    kb_out = kb;
    ct_out = ct;
    state_line_out = state_line;
    return true;
}

int64_t Dispatcher::sendNowPlayingCard(int64_t chat_id, const Json& np,
                                       const std::string& state_line_in) {
    const Json* track = np.find("track");
    if (!track || track->isNull()) return -1;
    std::string text;
    InlineKeyboard kb;
    ui_texts::CardTrack ct;
    std::string state_line;
    if (!nowPlayingCardParts(chat_id, np, state_line_in, text, kb, ct,
                             state_line))
        return -1;
    // Raw requester name for the rich photo path (rtPlain takes raw
    // text; ct.requester is already HTML-escaped for the HTML card).
    std::string requester;
    auto rn = store_.get("last_requester_name:" + std::to_string(chat_id));
    requester = rn ? *rn : "";
    std::string thumb = effectiveThumb(chat_id, trackThumb(track));
    CommandContext fake;
    fake.message.chat.id = chat_id;
    int64_t id = -1;
    bool is_photo = false;
    std::string last_err;
    if (thumb.empty() || rich::isUsableInputFile(thumb)) {
        // Rich card (rich_ui::nowPlayingCard): photo block when a
        // usable thumb exists, LIVE badge, facts table. Controls
        // stay on the styled reply-markup keyboard, so routing and
        // edit-in-place are unchanged; records as a text card.
        // No thumb: the same card without the media block. A URL
        // thumb is not a valid inputFile, so it keeps the old
        // sendPhoto attempt below (honest failure -> text card).
        bool paused = false;
        if (const Json* pp = np.find("paused")) paused = pp->asBool();
        if (const Json* pp = np.find("is_paused")) paused = pp->asBool();
        ui_texts::CardTrack rct = ct;
        if (!requester.empty()) rct.requester = requester;
        rich_ui::RichCard card = rich_ui::nowPlayingCard(
            rct, state_line,
            thumbnailsOn(chat_id) ? thumb : std::string(), paused, kb,
            text);
        std::string err;
        if (card.ok)
            id = tg_.sendRichMessage(chat_id, card.message, card.keyboard, 0, &err,
                                     card.classic_html);
        else
            err = card.error;
        if (id < 0) last_err = err;
    }
    if (id < 0 && !thumb.empty()) {
        std::string err;
        id = tg_.sendPhoto(chat_id, thumb, text, kb, &err);
        if (id > 0) is_photo = true;
        if (id < 0) last_err = err;
    }
    if (id < 0) {
        // No thumbnail (track or configured default), thumbnails off,
        // or the photo paths failed: text card (Rich Message).
        std::string err;
        id = tg_.sendMessageHtml(chat_id, text, kb, 0, &err);
        if (id < 0) last_err = err;
    }
    if (id > 0) {
        recordCard(chat_id, id, is_photo);
        std::string track_id =
            track->find("id") ? track->find("id")->asString() : "";
        reportCardId(chat_id, track_id, id);
    }
    if (id < 0)
        reportOwnerError("sendNowPlayingCard", chat_id, last_err);
    return id;
}

bool Dispatcher::buildQueueCard(int64_t chat_id, bool show_all,
                                std::string& text_out, InlineKeyboard& kb_out,
                                std::string& thumb_out,
                                ui_texts::CardTrack* now_out,
                                std::vector<ui_texts::CardTrack>* up_out,
                                std::size_t* total_out) {
    Json np, track;
    if (!nowPlaying(chat_id, np, track)) return false;
    std::string requester;
    auto rn = store_.get("last_requester_name:" + std::to_string(chat_id));
    requester = rn ? *rn : "";
    ui_texts::CardTrack now = cardTrack(track, requester);
    CommandContext fake;
    fake.message.chat.id = chat_id;
    Json body = Json::objectOf({
        {"chat_id", Json(chat_id)},
        {"action", Json("list")},
    });
    IpcResult q = vcCall(fake, "queue", body);
    if (!q.ok) return false;
    const Json* items = q.data.find("queue");
    std::vector<ui_texts::CardTrack> up;
    size_t total = 0;
    if (items) {
        // The list is the waiting queue only (§1.7, §10-D4): the
        // current track is never in it, so every item is up-next,
        // numbered 1..N in display order (display N is backend
        // waiting position N−1).
        total = items->size();
        size_t shown = show_all ? total
                                : std::min<size_t>(
                                      total,
                                      static_cast<size_t>(
                                          ui_texts::kQueuePageSize));
        for (size_t i = 0; i < shown; ++i) {
            const Json& item = items->asArray()[i];
            const Json* t = item.find("track");
            if (!t) continue;
            int64_t by = item.find("requested_by")
                             ? item.find("requested_by")->asInt()
                             : 0;
            up.push_back(cardTrack(*t, by));
        }
    }
    bool has_more = !show_all && total > up.size();
    text_out = ui_texts::queueText(now, up, total);
    kb_out = ui_texts::queueKeyboard(chat_id, up, has_more,
                                     total - up.size(), show_all);
    thumb_out = effectiveThumb(chat_id, trackThumb(&track));
    if (now_out) *now_out = now;
    if (up_out) *up_out = up;
    if (total_out) *total_out = total;
    return true;
}

void Dispatcher::renderQueueCard(const CommandContext& ctx, bool show_all) {
    int64_t chat = vcTarget(ctx);
    std::string text;
    InlineKeyboard kb;
    std::string thumb;
    ui_texts::CardTrack now;
    std::vector<ui_texts::CardTrack> up;
    std::size_t total = 0;
    if (!buildQueueCard(chat, show_all, text, kb, thumb, &now, &up,
                        &total)) {
        replyHtml(ctx, ui_texts::kQueueEmpty);
        return;
    }
    // Rich queue card: QUEUED badge + up-next table, styled delete
    // keyboard, classic queue text as fallback.
    if (replyRich(ctx, rich_ui::queueCard(now, up, total, kb, text, chat, store_.get("queue_shuffled:"+std::to_string(chat))==std::optional<std::string>("1"))) > 0)
        return;
    if (!thumb.empty() && thumbnailsOn(chat)) {
        if (replyPhoto(ctx, thumb, text, kb, false) > 0) return;
    }
    replyKb(ctx, text, kb);
}

bool Dispatcher::resolveQueueToken(int64_t chat_id,
                                   const std::string& token, Json& item_out,
                                   int64_t& position_out) {
    CommandContext fake;
    fake.message.chat.id = chat_id;
    Json body = Json::objectOf({
        {"chat_id", Json(chat_id)},
        {"action", Json("list")},
    });
    IpcResult q = vcCall(fake, "queue", body);
    if (!q.ok) return false;
    const Json* items = q.data.find("queue");
    if (!items) return false;
    // The list is the waiting queue only (§1.7, §10-D4): positions
    // are 0-based waiting indices, the current track is never in it.
    int64_t pos = 0;
    for (const auto& item : items->asArray()) {
        const Json* t = item.find("track");
        if (t) {
            std::string id = t->find("id") ? t->find("id")->asString() : "";
            if (ui_texts::trackToken(id) == token) {
                item_out = item;
                // The engine's remove wants the 0-based waiting
                // position: prefer the item's own "position" field
                // when the engine provides one, else the 0-based
                // index in the list.
                if (const Json* p = item.find("position"))
                    position_out = p->asInt();
                else
                    position_out = pos;
                return true;
            }
        }
        ++pos;
    }
    return false;
}

void Dispatcher::storeSearchSession(int64_t user_id,
                                    const std::string& query,
                                    const Json& results,
                                    int64_t message_id) {
    store_.set("search:" + std::to_string(user_id),
               query + "\n" + results.dump());
    store_.set("searchmsg:" + std::to_string(user_id),
               std::to_string(message_id));
}

bool Dispatcher::loadSearchSession(int64_t user_id, std::string& query_out,
                                   Json& results_out) {
    auto v = store_.get("search:" + std::to_string(user_id));
    if (!v || v->empty()) return false;
    size_t nl = v->find('\n');
    if (nl == std::string::npos) return false;
    query_out = v->substr(0, nl);
    try {
        results_out = Json::parse(v->substr(nl + 1));
    } catch (...) {
        return false;
    }
    return results_out.isArray();
}

bool Dispatcher::playSearchPick(const TgCallbackQuery& cq, int64_t user_id,
                                int n, std::string& error) {
    std::string query;
    Json results;
    if (!loadSearchSession(user_id, query, results)) {
        error = "expired";
        return false;
    }
    if (n < 1 || n > static_cast<int>(results.size())) {
        error = "range";
        return false;
    }
    const Json& t = results.asArray()[static_cast<size_t>(n) - 1];
    std::string id = t.find("id") ? t.find("id")->asString() : "";
    std::string url = t.find("url") ? t.find("url")->asString() : "";
    std::string title = t.find("title") ? t.find("title")->asString() : "";
    std::string q = !url.empty() ? url : (!id.empty() ? id : title);
    if (q.empty()) {
        error = "empty";
        return false;
    }
    // Delete the search message on a valid tap (§7).
    if (cq.has_message) tg_.deleteMessage(cq.chat_id, cq.message_id);
    CommandContext fake;
    fake.message.chat.id = cq.chat_id;
    fake.message.from.id = user_id;
    fake.message.from = cq.from;
    fake.command = "play";
    fake.args = q;
    onPlay(fake);
    return true;
}

std::string Dispatcher::availableCommandsList(bool is_sudo,
                                             bool is_owner) const {
    std::string list;
    auto add = [&list](const char* c) {
        if (!list.empty()) list += ", ";
        list += c;
    };
    for (const auto& h : ui_texts::kCmdHelpTable) {
        std::string cmd = h.cmd;
        if (cmd == "eval" || cmd == "sh" || cmd == "maintenance" ||
            cmd == "addsudo" || cmd == "delsudo") {
            if (!is_owner) continue;
        } else if (cmd == "blacklist" || cmd == "unblacklist" ||
                   cmd == "blacklisted" || cmd == "ac" ||
                   cmd == "activevc" || cmd == "broadcast" ||
                   cmd == "autoleave" || cmd == "speedtest" ||
                   cmd == "logs" || cmd == "logger" || cmd == "restart") {
            if (!is_sudo && !is_owner) continue;
        }
        add(h.cmd);
    }
    return list;
}

std::vector<std::string> Dispatcher::splitCb(const std::string& data) {
    std::vector<std::string> out;
    std::string cur;
    for (char c : data) {
        if (c == ':') {
            out.push_back(cur);
            cur.clear();
        } else {
            cur += c;
        }
    }
    out.push_back(cur);
    return out;
}

bool Dispatcher::callbackCanControl(int64_t chat_id, int64_t user_id) {
    if (isSudo(user_id)) return true;
    if (isChatAdmin(chat_id, user_id)) return true;
    if (isAuthUser(chat_id, user_id)) return true;
    return settingsFor(chat_id).admin_mode == 2;
}

void Dispatcher::refreshPanel(const TgCallbackQuery& cq, int64_t chat_id) {
    Json np, track;
    std::string now_title;
    std::string now_url;
    std::string next_title;
    std::string next_url;
    if (nowPlaying(chat_id, np, track)) {
        now_title = track.find("title") ? track.find("title")->asString()
                                        : "";
        now_url = track.find("url") ? track.find("url")->asString() : "";
        CommandContext fake;
        fake.message.chat.id = chat_id;
        Json body = Json::objectOf({
            {"chat_id", Json(chat_id)},
            {"action", Json("list")},
        });
        IpcResult q = vcCall(fake, "queue", body);
        if (q.ok) {
            const Json* items = q.data.find("queue");
            // Waiting-only list (§1.7): the next track is items[0],
            // never items[1] — the current track is not in the list.
            if (items && items->size() > 0) {
                const Json* nt =
                    items->asArray()[0].find("track");
                if (nt) {
                    next_title =
                        nt->find("title") ? nt->find("title")->asString()
                                          : "";
                    next_url =
                        nt->find("url") ? nt->find("url")->asString() : "";
                }
            }
        }
    }
    std::string text = ui_texts::menuPanelText(
        ui_texts::htmlEscape(now_title), now_url,
        ui_texts::htmlEscape(next_title), next_url);
    std::string err;
    tg_.editMessageText(chat_id, cq.message_id, text,
                        ui_texts::menuPanelKeyboard(chat_id),
                        &err);
}

void Dispatcher::refreshCard(const TgCallbackQuery& cq, int64_t chat_id) {
    Json np, track;
    if (!nowPlaying(chat_id, np, track)) return;
    int64_t card_id = 0;
    bool is_photo = false;
    if (!cardInfo(chat_id, card_id, is_photo) || card_id != cq.message_id)
        return;
    refreshCardText(chat_id, cq.message_id, is_photo, np);
    // The card now renders the current front track: move the
    // persisted card id onto it so the backend stays current
    // (queue-port Tier 6, item 32).
    std::string track_id =
        track.find("id") ? track.find("id")->asString() : "";
    reportCardId(chat_id, track_id, cq.message_id);
}

void Dispatcher::logToLogger(const std::string& text) {
    if (cfg_.logger_id == 0) return;
    auto on = store_.get("logger_on");
    if (on && *on == "0") return;
    std::string err;
    tg_.sendMessage(cfg_.logger_id, text, err);
}

void Dispatcher::scheduleDelete(int64_t chat_id, int64_t message_id,
                                int minutes) {
    std::lock_guard<std::mutex> lk(clean_mu_);
    clean_queue_.push_back(
        {chat_id, message_id,
         std::chrono::steady_clock::now() + std::chrono::minutes(minutes)});
}

void Dispatcher::scheduleDeleteAfter(int64_t chat_id, int64_t message_id,
                                     int seconds) {
    std::lock_guard<std::mutex> lk(clean_mu_);
    clean_queue_.push_back(
        {chat_id, message_id,
         std::chrono::steady_clock::now() +
             std::chrono::seconds(seconds)});
}

void Dispatcher::deleteCommandMessage(const CommandContext& ctx) {
    if (settingsFor(ctx.message.chat.id).cmd_delete)
        tg_.deleteMessage(ctx.message.chat.id, ctx.message.message_id);
}

// One POST to the single unified backend over the persistent UDS
// socket (contracts/uds-protocol.md). There is exactly one backend,
// so there is no per-service URL. No fallback, no /healthz pre-probe
// — a failed call reports the backend's exact error, never a silent
// retry elsewhere.
IpcResult Dispatcher::vcCall(const CommandContext& ctx, const std::string& action,
                             const Json& body) {
    (void)ctx;
    return ipc_.post(action, body, 30);
}

IpcResult Dispatcher::vcGet(const CommandContext& ctx, const std::string& action) {
    // GET /v1/<action>?chat_id=... on the one backend (10 s budget).
    // IpcClient::get translates the legacy path to the dotted contract
    // action.
    std::string path = "/v1/" + action +
                       "?chat_id=" + std::to_string(vcTarget(ctx));
    return ipc_.get(path, 10);
}

bool Dispatcher::nowPlaying(int64_t chat_id, Json& np_out, Json& track_out) {
    CommandContext fake;
    fake.message.chat.id = chat_id;
    IpcResult r = vcGet(fake, "now-playing");
    if (!r.ok) return false;
    const Json* np = r.data.find("now_playing");
    if (!np) return false;
    np_out = *np;
    const Json* track = np->find("track");
    if (!track) return false;
    track_out = *track;
    return true;
}

// HTTP API seam: the whole now-playing object for one chat, straight
// from the backend (same vcGet as the Telegram commands).
bool Dispatcher::apiNowPlaying(int64_t chat_id, Json& np_out,
                               std::string& error) {
    CommandContext fake;
    fake.message.chat.id = chat_id;
    IpcResult r = vcGet(fake, "now-playing");
    if (!r.ok) {
        error = r.describe();
        return false;
    }
    const Json* np = r.data.find("now_playing");
    if (!np || !np->isObject()) {
        error = "engine response has no now_playing object";
        return false;
    }
    // The backend answers 200 with an empty room when nothing plays:
    // a null track AND an empty queue is no playback state, not a track.
    const Json* track = np->find("track");
    const Json* queue = np->find("queue");
    bool has_track = track && !track->isNull();
    bool has_queue = queue && queue->isArray() && queue->size() > 0;
    if (!has_track && !has_queue) {
        error = "no playback state";
        return false;
    }
    np_out = *np;
    return true;
}

// HTTP API seam: the backend's queue list (POST /v1/queue action=list).
bool Dispatcher::apiQueueList(int64_t chat_id, Json& queue_out,
                              std::string& error) {
    CommandContext fake;
    fake.message.chat.id = chat_id;
    Json body = Json::objectOf({{"action", Json("list")},
                                {"chat_id", Json(chat_id)}});
    IpcResult r = vcCall(fake, "queue", body);
    if (!r.ok) {
        error = r.describe();
        return false;
    }
    const Json* q = r.data.find("queue");
    if (!q || !q->isArray()) {
        error = "engine response has no queue array";
        return false;
    }
    queue_out = *q;
    return true;
}

// HTTP API seam: vc.join (POST /v1/join). The backend owns the call:
// a vc.join asks the backend to join, and the backend drives the
// duplex JoinRequest handshake (onJoinRequest) for the TDLib
// joinVideoChat half. Same join as /join, minus the Telegram
// permission check and reply.
bool Dispatcher::joinVoice(int64_t chat_id, std::string& error) {
    // Already in a call: nothing to join.
    if (callActive(chat_id)) return true;
    CommandContext fake;
    fake.message.chat.id = chat_id;
    IpcResult r = vcCall(fake, "join",
                         Json::objectOf({{"chat_id", Json(chat_id)}}));
    if (!r.ok) {
        error = r.describe();
        return false;
    }
    setCallActive(chat_id, true);
    return true;
}

// HTTP API seam: vc.mute (POST /v1/mute). Same mute as /mute, minus
// the Telegram permission check and reply. The "already muted/unmuted"
// short-circuit of /mute is NOT reproduced here — the endpoint reports
// the requested state after a real backend mute/unmute (or an honest
// error), so a repeated mute is a success, not a refusal.
bool Dispatcher::muteVoice(int64_t chat_id, bool mute,
                           std::string& error) {
    Json np, track;
    if (!nowPlaying(chat_id, np, track) && !callActive(chat_id)) {
        error = "Nothing is playing.";
        return false;
    }
    CommandContext fake;
    fake.message.chat.id = chat_id;
    IpcResult r = vcCall(fake, "mute",
                         Json::objectOf({{"chat_id", Json(chat_id)},
                                         {"muted", Json(mute)}}));
    if (!r.ok) {
        error = r.describe();
        return false;
    }
    setChatRtField(chat_id, "muted", mute ? "1" : "0");
    return true;
}

void Dispatcher::setCallActive(int64_t chat_id, bool active) {
    if (active)
        store_.set("call:" + std::to_string(chat_id), "1");
    else
        store_.del("call:" + std::to_string(chat_id));
}

bool Dispatcher::callActive(int64_t chat_id) const {
    auto v = store_.get("call:" + std::to_string(chat_id));
    return v && *v == "1";
}

std::optional<int64_t> Dispatcher::extractUserId(const CommandContext& ctx) {
    if (ctx.message.has_reply_to && ctx.message.reply_from_id != 0)
        return ctx.message.reply_from_id;
    auto args = splitArgs(ctx.args);
    if (args.empty()) return std::nullopt;
    const std::string& a = args[0];
    if (!a.empty() && a[0] == '@') {
        int64_t id = tg_.getChatId(a);
        if (id != 0) return id;
        return std::nullopt;
    }
    if (isDigits(a)) {
        try {
            return std::stoll(a);
        } catch (...) {
            return std::nullopt;
        }
    }
    return std::nullopt;
}

// --- formatting ------------------------------------------------------------
std::string Dispatcher::fmtTrack(const Json& track) {
    std::string title =
        track.find("title") ? track.find("title")->asString() : "?";
    std::string artist =
        track.find("artist") ? track.find("artist")->asString() : "";
    std::string out = title;
    if (!artist.empty()) out += " — " + artist;
    int64_t dur =
        track.find("duration_sec") ? track.find("duration_sec")->asInt() : 0;
    std::string d = fmtDuration(dur);
    if (!d.empty()) out += " [" + d + "]";
    return out;
}


std::string Dispatcher::fmtQueue(const Json& data) {
    const Json* q = data.find("queue");
    if (!q || q->size() == 0) return "Queue is empty.";
    std::string out = "Queue (" + std::to_string(q->size()) + "):\n";
    size_t i = 0;
    for (const auto& item : q->asArray()) {
        const Json* track = item.find("track");
        if (!track) continue;
        out += std::to_string(++i) + ". " + fmtTrack(*track);
        const Json* by = item.find("requested_by");
        if (by) out += " (by " + std::to_string(by->asInt()) + ")";
        out += "\n";
    }
    return out;
}

std::string Dispatcher::fmtSeconds(int64_t sec) {
    return fmtDuration(sec);
}

// --- background loops --------------------------------------------------------
// Clean-mode sweeper only. The 5-second loop/autoplay watcher and the
// core-follow pass are DELETED (Phase 2): track transitions are
// backend-driven events (onBackendEvent), and autoplay is the
// backend's job — the core no longer polls engine state on a timer.
Dispatcher::~Dispatcher() { stopBackground(); }

void Dispatcher::startBackground() {
    if (bg_thread_.joinable()) return;
    bg_stop_ = false;
    workers_.reopen();
    bg_thread_ = std::thread([this] { backgroundLoop(); });
}

void Dispatcher::stopBackground() {
    {
        std::lock_guard<std::mutex> lock(worker_wait_mu_);
        bg_stop_ = true;
    }
    worker_wait_cv_.notify_all();
    if (bg_thread_.joinable()) bg_thread_.join();
    workers_.stop();
}

bool Dispatcher::waitForShutdown(std::chrono::seconds duration) {
    std::unique_lock<std::mutex> lock(worker_wait_mu_);
    return worker_wait_cv_.wait_for(lock, duration, [this] { return bg_stop_.load(); });
}

void Dispatcher::backgroundLoop() {
    while (!waitForShutdown(std::chrono::seconds(5))) sweepClean();
}

void Dispatcher::sweepClean() {
    std::vector<PendingDelete> due;
    {
        std::lock_guard<std::mutex> lk(clean_mu_);
        auto now = std::chrono::steady_clock::now();
        auto it = clean_queue_.begin();
        while (it != clean_queue_.end()) {
            if (it->at <= now) {
                due.push_back(*it);
                it = clean_queue_.erase(it);
            } else {
                ++it;
            }
        }
    }
    // The sweeper runs on the background thread, and TDLib calls belong
    // on the main thread (see the header note): queue the deletes and
    // let processPendingWork() run them.
    for (auto& d : due) {
        std::lock_guard<std::mutex> lk(work_mu_);
        pending_work_.push_back(
            [this, chat = d.chat, message = d.message] {
                tg_.deleteMessage(chat, message);
            });
    }
}

// --- backend-driven duplex hooks (Phase 2) ----------------------------------
// onBackendEvent runs on the IpcClient reader thread: enqueue only,
// never touch TDLib here.
void Dispatcher::onBackendEvent(const std::string& event, const Json& data) {
    std::lock_guard<std::mutex> lk(work_mu_);
    pending_work_.push_back(
        [this, event, data] { onTrackEvent(event, data); });
}

// onJoinRequest runs on an IpcClient worker thread: execute the TDLib join
// directly on the shared assistant session and return the response.
// Previously enqueued to main thread, which caused a distributed deadlock
// when main thread was blocked inside vcCall("play").
Json Dispatcher::onJoinRequest(const Json& request) {
    const Json* rtype = request.find("type");
    if (rtype && rtype->asString() == "leave_request") {
        const Json* chat = request.find("chat_id");
        const Json* gcid_j = request.find("group_call_id");
        int64_t chat_id = chat ? chat->asInt() : 0;
        int32_t gcid = gcid_j ? static_cast<int32_t>(gcid_j->asInt(0)) : 0;
        const Json* aid = request.find("assistant_id");
        TdLibClient* leave_client =
            assistantClientFor(aid ? aid->asString() : "");
        if (!leave_client) leave_client = &assistant_;
        std::string err;
        // Always resolve the CURRENT group call id from the chat:
        // the backend-cached id can be stale (2026-12-13:
        // leaveGroupCall on stale id returned GROUPCALL_JOIN_MISSING
        // while assistant was still joined in the live call).
        int32_t fresh = chat_id != 0 ? groupCallId(*leave_client, chat_id, err) : 0;
        bool left = false;
        if (leave_client->available()) {
            // Try fresh id first, then the passed id if different.
            int32_t ids[2] = {fresh, gcid};
            for (int i = 0; i < 2 && !left; ++i) {
                int32_t id = ids[i];
                if (id <= 0 || (i == 1 && id == fresh)) continue;
                Json req = Json::objectOf({
                    {"@type", Json("leaveGroupCall")},
                    {"group_call_id", Json(static_cast<int64_t>(id))},
                });
                Json resp = leave_client->call(req, 15.0);
                const Json* type = resp.find("@type");
                if (!resp.isNull() &&
                    !(type && type->asString() == "error")) {
                    left = true;
                    gcid = id;
                } else {
                    const Json* msg = resp.find("message");
                    err = msg ? msg->asString()
                              : "leaveGroupCall timed out";
                }
            }
            // No live group call on the chat = already left.
            if (!left && fresh == 0) left = true;
        }
        if (chat_id != 0) {
            setCallActive(chat_id, false);
            if (gcid != 0) group_call_chats_.erase(gcid);
        }
        std::cerr << "[voice] leaveGroupCall chat " << chat_id
                  << " group_call_id " << gcid << " left=" << left
                  << (err.empty() ? "" : " err=" + err) << "\n";
        if (!left) {
            return Json::objectOf(
                {{"ok", Json(false)},
                 {"error", Json::objectOf(
                               {{"code", Json("internal")},
                                {"message", Json(err.empty() ? "leave failed" : err)}})}});
        }
        return Json::objectOf(
            {{"ok", Json(true)},
             {"data", Json::objectOf({{"left", Json(true)}})}});
    }
    const Json* chat = request.find("chat_id");
    const Json* sdp = request.find("local_sdp");
    if (!chat || !sdp || sdp->asString().empty()) {
        return Json::objectOf(
            {{"ok", Json(false)},
             {"error",
              Json::objectOf(
                  {{"code", Json("bad_request")},
                   {"message",
                    Json("JoinRequest needs chat_id + local_sdp")}})}});
    }
    Json resp;
    std::string err;
    const Json* aid = request.find("assistant_id");
    const Json* video_j = request.find("video");
    bool video = video_j && video_j->asBool();
    if (doJoinVideoChat(chat->asInt(), sdp->asString(),
                        aid ? aid->asString() : "", resp, err, video)) {
        return Json::objectOf(
            {{"ok", Json(true)}, {"data", resp}});
    }
    return Json::objectOf(
        {{"ok", Json(false)},
         {"error",
          Json::objectOf({{"code", Json("internal")},
                          {"message", Json(err)}})}});
}

// MAIN THREAD ONLY: run queued outbound work, then pending joins.
void Dispatcher::tickProgressCards() {
    return;  // no progress bar: no pointless edits while playing
    auto now = std::chrono::steady_clock::now();
    if (now - last_progress_tick_ < std::chrono::seconds(15)) return;
    last_progress_tick_ = now;
    for (const std::string& key : store_.keys("card:")) {
        int64_t chat_id = 0;
        try {
            chat_id = std::stoll(key.substr(5));
        } catch (...) {
            continue;
        }
        if (!callActive(chat_id)) continue;
        if (play_status_.find(chat_id) != play_status_.end()) continue;
        Json np, track;
        if (!nowPlaying(chat_id, np, track)) continue;
        bool paused = false;
        if (const Json* pp = np.find("paused")) paused = pp->asBool();
        if (const Json* pp = np.find("is_paused")) paused = pp->asBool();
        if (paused) continue;
        editNowPlayingCard(chat_id, np);
    }
}

void Dispatcher::processPendingWork() {
    tickReverts();  // TODO1-D timed pause/mute
    std::vector<std::function<void()>> work;
    {
        std::lock_guard<std::mutex> lk(work_mu_);
        work.swap(pending_work_);
    }
    for (auto& w : work) {
        try {
            w();
        } catch (const std::exception& e) {
            std::cerr << "[dispatcher] queued work threw: " << e.what()
                      << "\n";
        }
    }
    // Throttled /play status edits whose window has elapsed.
    flushPlayStatusEdits();
    tickProgressCards();
    std::vector<PendingJoin> joins;
    {
        std::lock_guard<std::mutex> lk(joins_mu_);
        joins.swap(pending_joins_);
    }
    for (auto& j : joins) {
        Json resp;
        std::string err;
        if (doJoinVideoChat(j.chat_id, j.local_sdp, resp, err,
                            j.video)) {
            j.done->set_value(Json::objectOf(
                {{"ok", Json(true)}, {"data", resp}}));
        } else {
            j.done->set_value(Json::objectOf(
                {{"ok", Json(false)},
                 {"error",
                  Json::objectOf({{"code", Json("internal")},
                                  {"message", Json(err)}})}}));
        }
    }
}

// Main-thread handling of one dequeued backend event.
void Dispatcher::onTrackEvent(const std::string& event, const Json& data) {
    if (event == "ListenRoomReentry") {
        // Backend asks the room owner to approve a kicked member's
        // re-entry: DM with the owner-bound approve button.
        const Json* owner = data.find("owner_id");
        const Json* user = data.find("user_id");
        const Json* cb = data.find("callback_data");
        const Json* url = data.find("room_url");
        int64_t owner_id = owner ? owner->asInt() : 0;
        if (owner_id == 0) return;
        std::string text = "User " +
            std::to_string(user ? user->asInt() : 0) +
            " requests re-entry to your room.";
        InlineKeyboard kb;
        if (cb && !cb->asString().empty())
            kb.push_back({InlineButton::callback("Approve re-entry",
                                                 cb->asString(),
                                                 ButtonStyle::Success)});
        if (url && !url->asString().empty())
            kb.push_back({InlineButton::link("Open room", url->asString(),
                                             ButtonStyle::Primary)});
        std::string err;
        tg_.sendMessageHtml(owner_id, text, kb, 0, &err);
        return;
    }
    // ML pushes (step 6) may target a user DM (chat_id 0, user_id set).
    if (event == "RecReady" || event == "CompanionMessage" ||
        event == "MlListenDone") {
        onMlEvent(event, data);
        return;
    }
    if (event == "SoulseekPM") {
        const Json* uid = data.find("user_id");
        const Json* un = data.find("username");
        const Json* tx = data.find("text");
        int64_t user_id = uid ? uid->asInt() : 0;
        if (user_id == 0) return;
        std::string username = un ? un->asString() : "";
        std::string err;
        int64_t sent = tg_.sendMessageHtml(
            user_id,
            "<b>Soulseek — " + ui_texts::htmlEscape(username) +
                "</b>\n" +
                ui_texts::htmlEscape(tx ? tx->asString() : "") +
                "\n\n<i>Reply to this message to answer.</i>",
            InlineKeyboard{}, 0, &err);
        if (sent > 0) {
            ipc_.post("soulseek.chat.delivered",
                      Json::objectOf(
                          {{"user_id", Json(user_id)},
                           {"message_id", Json(sent)},
                           {"username", Json(username)}}),
                      10);
        }
        return;
    }
    // Port group B admin events (items 11/16): no chat_id, DM sudoers.
    if (event == "NetEaseCookie") {
        std::string text = data.find("text")
                               ? data.find("text")->asString()
                               : "NetEase cookie state changed.";
        dmSudoers("<b>NetEase</b>\n" + ui_texts::htmlEscape(text),
                  InlineKeyboard{});
        return;
    }
    if (event == "UploadPending") {
        std::string id = data.find("id") ? data.find("id")->asString() : "";
        std::string name =
            data.find("name") ? data.find("name")->asString() : id;
        int64_t audio = data.find("audio") ? data.find("audio")->asInt() : 0;
        InlineKeyboard kb;
        if (!id.empty()) {
            kb.push_back(
                {InlineButton::callback("Keep original",
                                        "pl:up:keep:" + id,
                                        ButtonStyle::Primary),
                 InlineButton::callback("Identify & tag",
                                        "pl:up:identify:" + id,
                                        ButtonStyle::Success)});
            kb.push_back({InlineButton::callback("Reject",
                                                 "pl:up:reject:" + id,
                                                 ButtonStyle::Danger)});
        }
        dmSudoers("<b>Upload pending</b>\n" +
                      ui_texts::htmlEscape(name) + " — " +
                      std::to_string(audio) +
                      " audio file(s).\nManual match: <code>/import " +
                      ui_texts::htmlEscape(id) +
                      " &lt;streaming-url|deezer-album-id&gt;</code>",
                  kb);
        return;
    }
    if (event == "UploadRejected") {
        std::string name =
            data.find("name") ? data.find("name")->asString() : "";
        std::string err =
            data.find("error") ? data.find("error")->asString() : "";
        dmSudoers("<b>Upload rejected</b>\n" +
                      ui_texts::htmlEscape(name) + "\n" +
                      ui_texts::htmlEscape(err),
                  InlineKeyboard{});
        return;
    }
    const Json* chat = data.find("chat_id");
    int64_t chat_id = chat ? chat->asInt() : 0;
    if (chat_id == 0) return;
    if (event == "CompassDelivery") {
        onCompassDelivery(data);
        return;
    }
    if (event == "PlayProgress") {
        // Progress for an in-flight /play (resolved / thumbnail /
        // joining): edit that play's status message in place.
        onPlayProgress(data);
        return;
    }
    if (event == "TrackAdvanced") return; // TrackStarted renders card once
    if (event == "TrackStarted" || event == "TrackChanged") {
        {
            auto hit = playnow_handled_.find(chat_id);
            if (hit != playnow_handled_.end()) {
                Json np0, track0;
                if (nowPlaying(chat_id, np0, track0)) {
                    std::string tid = track0.find("id") ? track0.find("id")->asString() : "";
                    if (tid == hit->second) { playnow_handled_.erase(hit); return; }
                }
            }
        }
        // The track that just started may have a queued card:
        // settle it to Now Playing, Play Now button gone.
        {
            Json np0, track0;
            if (nowPlaying(chat_id, np0, track0)) {
                std::string tid = track0.find("id")
                                      ? track0.find("id")->asString()
                                      : "";
                if (!tid.empty())
                    settleQueueCard(chat_id,
                                    ui_texts::trackToken(tid),
                                    "Now Playing");
            }
        }
        // A /play is in flight for this chat: it owns the card
        // transition, and its completion renders the card. Refreshing
        // here would send a SECOND card — the TrackStarted for the
        // new track arrives before the play's completion lambda is
        // drained (FIFO: the event was enqueued first).
        if (play_status_.find(chat_id) != play_status_.end()) return;
        // The backend advanced the track: refresh the Telegram card
        // from the backend's now-playing (the event is the trigger;
        // the backend is the source of truth for the track).
        Json np, track;
        if (!nowPlaying(chat_id, np, track)) return;
        // Every new song: send new Now Playing, delete previous.
        int64_t old_id = 0; bool old_photo = false;
        bool had_old = cardInfo(chat_id, old_id, old_photo);
        int64_t new_id = sendNowPlayingCard(chat_id, np, "");
        if (had_old && new_id > 0 && old_id != new_id)
            tg_.deleteMessage(chat_id, old_id);
        return;
    }
    if (event == "TrackEnded") {
        Json npq, tq;
        if (nowPlaying(chat_id, npq, tq)) {
            const Json* q = npq.find("queue");
            if (q && q->size() > 0) {
                int64_t cid=0; bool ph=false;
                if (cardInfo(chat_id,cid,ph)) { std::string e; InlineKeyboard empty; editCard(chat_id,cid,ph,"<b>Preparing next song\u2026</b>",empty,&e); }
                return;
            }
        }
    }
    if (event == "TrackEnded" || event == "QueueEmpty") {
        settleAllQueueCards(chat_id, "Removed from queue");
        // Nothing follows this track: the backend stopped, so the call
        // is inactive, and the recorded card goes idle instead of
        // showing a stale track.
        setCallActive(chat_id, false);
        int64_t card_id = 0;
        bool is_photo = false;
        if (!cardInfo(chat_id, card_id, is_photo)) return;
        std::string err;
        InlineKeyboard empty;
        editCard(chat_id, card_id, is_photo, ui_texts::kNowIdle, empty,
                 &err);
        return;
    }
    if (event == "LiveVoiceState") {
        // A running live session means the call is joined even
        // when the music queue drained (QueueEmpty marks it
        // inactive; the AI keeps the call).
        const Json* running = data.find("running");
        if (running && running->asBool()) setCallActive(chat_id, true);
        // Join/leave already rendered their card from the
        // command/callback response; only an unrecoverable loss
        // (state=failed) needs a fresh notice here.
        const Json* state = data.find("state");
        if (state && state->asString() == "failed") {
            const Json* reason = data.find("last_error");
            std::string err;
            tg_.sendMessageHtml(
                chat_id,
                "<b>Live Voice stopped</b>\n" +
                    ui_texts::htmlEscape(reason ? reason->asString()
                                                : "provider session lost"),
                liveStatusKeyboard(chat_id, false), 0, &err);
        }
        return;
    }
    if (event == "LiveVoiceParticipant") {
        const Json* action = data.find("action");
        const Json* name = data.find("name");
        std::string err;
        tg_.sendMessageHtml(
            chat_id,
            ui_texts::htmlEscape(name ? name->asString() : "Someone") +
                (action && action->asString() == "left"
                     ? " left the voice chat."
                     : " joined the voice chat."),
            InlineKeyboard{}, 0, &err);
        return;
    }
    if (event == "LiveVoiceSpeaking") {
        // In-call speaking notes stay in the call; the group
        // chat is not spammed per reply turn.
        return;
    }
    if (event == "VoiceError") {
        const Json* msg = data.find("message");
        std::string text = msg ? msg->asString() : "voice error";
        // One failure, one bubble: if a /play is in flight its IPC
        // result renders the error on the ack message; if the same
        // error was just rendered, this event is its duplicate.
        if (play_status_.count(chat_id)) return;
        // Playback still running (e.g. a failed seek kept the
        // current feed): no error bubble alongside the Playing
        // card (user order 2026-12-12).
        if (callActive(chat_id)) {
            Json np, track;
            if (nowPlaying(chat_id, np, track)) return;
        }
        auto dup = last_voice_error_.find(chat_id);
        if (dup != last_voice_error_.end() &&
            std::time(nullptr) - dup->second.second < 60 &&
            (dup->second.first.find(text) != std::string::npos ||
             text.find(dup->second.first) != std::string::npos))
            return;
        last_voice_error_[chat_id] = {text, (int64_t)std::time(nullptr)};
        const Json* code = data.find("code");
        std::string err;
        tg_.sendMessageHtml(
            chat_id,
            "<b>Could not play that</b>\n"
            "Try again in a moment, or play another song.\n"
            "<details><summary>Details</summary>" +
                ui_texts::htmlEscape(
                    (code ? code->asString() + ": " : "") + text) +
                "</details>",
            InlineKeyboard{}, 0, &err);
        return;
    }
    if (event == "DownloadReady") {
        // Async/resumed download outcome (crash journal): the
        // sync path already delivered, so this fires only for
        // jobs whose POST response never reached the user.
        const Json* fp = data.find("file_path");
        const Json* ti = data.find("title");
        std::string file_path = fp ? fp->asString() : "";
        std::string title = ti ? ti->asString() : "";
        std::string err;
        if (!file_path.empty() &&
            std::filesystem::exists(file_path) &&
            tg_.sendAudioFile(chat_id, file_path,
                              title.empty()
                                  ? ""
                                  : "<b>" +
                                        ui_texts::htmlEscape(title) +
                                        "</b>",
                              &err) >= 0)
            return;
        tg_.sendMessageHtml(
            chat_id,
            "<b>Download finished</b>" +
                (title.empty()
                     ? ""
                     : ": " + ui_texts::htmlEscape(title)) +
                (file_path.empty()
                     ? ""
                     : "\nFile: " +
                           ui_texts::htmlEscape(file_path)),
            InlineKeyboard{}, 0, &err);
        return;
    }
    if (event == "DownloadFailed") {
        const Json* ti = data.find("title");
        const Json* er = data.find("error");
        std::string err;
        tg_.sendMessageHtml(
            chat_id,
            ui_texts::dlFailedText(
                (ti && !ti->asString().empty()
                     ? ti->asString() + ": "
                     : "") +
                (er ? er->asString() : "download failed")),
            InlineKeyboard{}, 0, &err);
        return;
    }
    // Unknown events: no UI action (forward compatibility).
}

// --- /play async status flow (NoxBeats/TgMusicBot/Parvati) -------------
// One message, sent the moment /play lands, edited in place as each
// step completes. All of these run on the main thread (the only
// thread that may call TDLib); the worker thread only runs IPC and
// enqueues its outcome to pending_work_.

int64_t Dispatcher::sendPlayStatus(const CommandContext& ctx, int64_t chat,
                                   const std::string& text) {
    std::string err;
    // Plain single-emoji message ONLY: no rich wrapper, no
    // entities, nothing extra — otherwise Telegram does not
    // animate the ack emoji (user order 2026-12-12).
    int64_t id = tg_.sendPlainTextId(chat, text,
                                     ctx.message.message_id, &err);
    if (id <= 0) return -1;
    PlayStatus st;
    st.message_id = id;
    st.last_edit_us = telemetry::nowUs();
    st.last_text = text;
    play_status_[chat] = st;
    return id;
}

void Dispatcher::clearPlayStatus(int64_t chat, int64_t status_id) {
    auto it = play_status_.find(chat);
    if (it != play_status_.end() && it->second.message_id == status_id)
        play_status_.erase(it);
}

void Dispatcher::dropPlayStatus(int64_t chat, int64_t status_id) {
    tg_.deleteMessage(chat, status_id);
    clearPlayStatus(chat, status_id);
}

bool Dispatcher::editPlayStatus(int64_t chat, int64_t status_id,
                                const std::string& text,
                                const InlineKeyboard& kb, bool force) {
    auto it = play_status_.find(chat);
    if (it == play_status_.end() ||
        it->second.message_id != status_id)
        return false;  // stale play, or already finished
    PlayStatus& st = it->second;
    // Never re-send identical text (TDLib 400 "message is not
    // modified") — including for forced terminal edits, whose text
    // always differs from the status text in practice.
    if (text == st.last_text) return true;
    int64_t now = telemetry::nowUs();
    if (!force && now - st.last_edit_us < 1000000) {
        // Same-message edits are flood-controlled: remember the
        // newest text and apply it from processPendingWork() once
        // the window elapsed. A newer stage overwrites the pending
        // one — the final card always supersedes them.
        st.pending_text = text;
        st.pending_kb = kb;
        st.has_pending = true;
        return true;
    }
    std::string err;
    if (!tg_.editMessageText(chat, status_id, text, kb, &err)) return false;
    st.last_edit_us = now;
    st.last_text = text;
    st.has_pending = false;
    st.pending_text.clear();
    return true;
}

void Dispatcher::flushPlayStatusEdits() {
    int64_t now = telemetry::nowUs();
    for (auto& kv : play_status_) {
        PlayStatus& st = kv.second;
        if (!st.has_pending) continue;
        if (now - st.last_edit_us < 1000000) continue;
        std::string err;
        if (tg_.editMessageText(kv.first, st.message_id, st.pending_text,
                                st.pending_kb, &err)) {
            st.last_edit_us = now;
            st.last_text = st.pending_text;
        }
        st.has_pending = false;
        st.pending_text.clear();
    }
}

void Dispatcher::onPlayProgress(const Json& data) {
    // No next-action narration (user order 2026-12-12): resolved /
    // thumbnail / joining stages stay in the background. The emoji
    // ack is edited exactly once, into the final card or error.
    (void)data;
}

// Edit the recorded now-playing card for a chat in place; send a fresh
// card when none is recorded.
void Dispatcher::editNowPlayingCard(int64_t chat_id, const Json& np) {
    // Prefer the card id the backend persisted on the track
    // (vc.card, queue-port Tier 6 item 32): it survives a core
    // restart and a lost state.json, while the local recordCard
    // entry covers only this core's own sends. Fall back to the
    // recorded card; send a fresh card when neither knows one.
    // (Correction to the port-list premise: recordCard is NOT
    // in-memory only — Store::set writes state.json on every set,
    // so a plain core restart keeps it. The backend copy is the
    // second durable home: it survives core data loss / a fresh
    // deploy, and it surfaces the id in the NowPlaying snapshot
    // for any consumer.)
    const Json* track = np.find("track");
    int64_t card_id = 0;
    bool is_photo = false;
    bool have = false;
    if (track) {
        if (const Json* cid = track->find("card_message_id"))
            if (cid->asInt() > 0) {
                card_id = cid->asInt();
                have = true;
            }
    }
    if (have) {
        // The edit kind still comes from the recorded card when
        // it agrees; editCard falls back to the other kind on
        // failure, so an unknown kind is a retry, not a failure.
        int64_t rec_id = 0;
        bool rec_photo = false;
        if (cardInfo(chat_id, rec_id, rec_photo) && rec_id == card_id)
            is_photo = rec_photo;
    } else if (cardInfo(chat_id, card_id, is_photo)) {
        have = true;
    }
    if (!have) {
        sendNowPlayingCard(chat_id, np, "");
        return;
    }
    refreshCardText(chat_id, card_id, is_photo, np);
    // The card now renders the current front track: move the
    // persisted card id onto it so the backend stays current.
    if (track) {
        std::string track_id =
            track->find("id") ? track->find("id")->asString() : "";
        reportCardId(chat_id, track_id, card_id);
    }
}

// Render the now-playing card text + keyboard for a chat and edit the
// given card message with it.
void Dispatcher::refreshCardText(int64_t chat_id, int64_t message_id,
                                 bool is_photo, const Json& np) {
    const Json* track = np.find("track");
    if (!track || track->isNull()) return;
    std::string requester;
    auto rn = store_.get("last_requester_name:" + std::to_string(chat_id));
    requester = rn ? *rn : "";
    ui_texts::CardTrack ct = cardTrack(*track, requester);
    ct.quality_line = qualityLine(chat_id);
    if (const Json* q = np.find("queue"); q && q->size() > 0) {
        const Json& item = q->asArray()[0];
        const Json* qt = item.find("track");
        if (qt && qt->find("title"))
            ct.next_title = ui_texts::htmlEscape(
                rich::htmlUnescape(qt->find("title")->asString()));
    }
    if (auto rid = store_.get("last_requester_id:" +
                              std::to_string(chat_id)))
        try { ct.requester_id = std::stoll(*rid); } catch (...) {}
    // Same thumbnail-as-hyperlink fallback as nowPlayingCardParts
    // (item 27), for the text-card refresh: a photo card keeps
    // the watch URL (the photo is already showing), a text card
    // with no local photo links the title to the thumbnail URL.
    if (!is_photo && thumbnailsOn(chat_id) &&
        effectiveThumb(chat_id, trackThumb(track)).empty() &&
        !ct.thumb_url.empty())
        ct.url = ct.thumb_url;
    int64_t pos = np.find("position_sec") ? np.find("position_sec")->asInt()
                                          : 0;
    int64_t dur =
        track->find("duration_sec") ? track->find("duration_sec")->asInt()
                                    : 0;
    bool paused = false;
    if (const Json* p = np.find("paused")) paused = p->asBool();
    if (const Json* p = np.find("is_paused")) paused = p->asBool();
    bool autoplay = true;  // default ON (2026-12-12)
    if (const Json* a = np.find("autoplay")) autoplay = a->asBool();
    if (const Json* a = np.find("autoplay_enabled")) autoplay = a->asBool();
    int loop = 0;
    if (const Json* l = np.find("loop")) loop = static_cast<int>(l->asInt());
    if (const Json* l = np.find("loop_count"))
        loop = static_cast<int>(l->asInt());
    if (loop == 0) loop = chatRtIntField(chat_id, "loop", 0);
    std::string text = ui_texts::nowPlayingText(ct);
    InlineKeyboard kb = ui_texts::playerKeyboard(
        chat_id, paused, autoplay, loop, ct.token, true, pos, dur,
        settingsFor(chat_id).thumbnails);
    // Rich edit with the photo block: a plain text edit strips the
    // thumbnail the send put there (seek tap ate it, 2026-12-11).
    std::string thumb = effectiveThumb(chat_id, trackThumb(track));
    if (!is_photo) {
        ui_texts::CardTrack rct = ct;
        if (!requester.empty()) rct.requester = requester;
        rich_ui::RichCard card = rich_ui::nowPlayingCard(
            rct, "", thumbnailsOn(chat_id) ? thumb : std::string(),
            paused, kb, text);
        std::string rerr;
        if (card.ok &&
            tg_.editRichMessage(chat_id, message_id, card.message,
                                card.keyboard,
                                &rerr))
            return;
        // MESSAGE_NOT_MODIFIED: card already shows exactly this
        // (progress ticker with nothing changed). That is success
        // — falling through to a classic text edit strips the
        // thumbnail and nested Now/source/profile buttons
        // (user report 2026-12-12, log-proven).
        if (rerr.find("MESSAGE_NOT_MODIFIED") != std::string::npos)
            return;
        std::cerr << "[card] rich refresh edit failed in chat "
                  << chat_id << ": " << rerr << "; text edit\n";
    }
    std::string err;
    editCard(chat_id, message_id, is_photo, text, kb, &err);
}

// --- duplex join: TDLib signalling on the shared assistant session --------
// Ported from the deleted TdLibVoiceCall (voice_call.cpp) minus the
// ntgcalls half: the backend owns the call and the audio, the core
// only runs getChat / createVideoChat / joinVideoChat and hands the
// remote transport payload back.
int32_t Dispatcher::groupCallId(int64_t chat_id, std::string& error) {
    return groupCallId(assistant_, chat_id, error);
}

int32_t Dispatcher::groupCallId(TdLibClient& client, int64_t chat_id,
                                std::string& error) {
    Json req = Json::objectOf({
        {"@type", Json("getChat")},
        {"chat_id", Json(chat_id)},
    });
    Json resp = client.call(req, 30.0);
    if (resp.isNull()) {
        error = "getChat timed out for chat " + std::to_string(chat_id);
        return -1;
    }
    const Json* type = resp.find("@type");
    if (type && type->asString() == "error") {
        const Json* msg = resp.find("message");
        error = "getChat failed: " +
                (msg ? msg->asString() : std::string("?"));
        return -1;
    }
    const Json* vc = resp.find("video_chat");
    if (!vc) {
        error = "getChat response has no video_chat";
        return -1;
    }
    const Json* gcid = vc->find("group_call_id");
    return gcid ? static_cast<int32_t>(gcid->asInt(0)) : 0;
}

int32_t Dispatcher::createVideoChat(int64_t chat_id, const std::string& title,
                                    std::string& error) {
    return createVideoChat(assistant_, chat_id, title, error);
}

int32_t Dispatcher::createVideoChat(TdLibClient& client, int64_t chat_id,
                                    const std::string& title,
                                    std::string& error) {
    Json req = Json::objectOf({
        {"@type", Json("createVideoChat")},
        {"chat_id", Json(chat_id)},
        {"title", Json(title)},
        {"start_date", Json(0)},
        {"is_rtmp_stream", Json(false)},
    });
    Json resp = client.call(req, 30.0);
    if (resp.isNull()) {
        error = "createVideoChat timed out for chat " +
                std::to_string(chat_id);
        return 0;
    }
    const Json* type = resp.find("@type");
    if (type && type->asString() == "error") {
        const Json* msg = resp.find("message");
        error = "createVideoChat failed: " +
                (msg ? msg->asString() : std::string("?"));
        return 0;
    }
    const Json* id = resp.find("id");
    return id ? static_cast<int32_t>(id->asInt(0)) : 0;
}

std::string Dispatcher::joinVideoChat(int32_t group_call_id,
                                      const std::string& local_sdp,
                                      bool video, std::string& error) {
    return joinVideoChat(assistant_, group_call_id, local_sdp, video,
                         error);
}

std::string Dispatcher::joinVideoChat(TdLibClient& client,
                                      int32_t group_call_id,
                                      const std::string& local_sdp,
                                      bool video, std::string& error) {
    int32_t audio_source_id = 0;
    try {
        Json sdp_json = Json::parse(local_sdp);
        const Json* ssrc_val = sdp_json.find("ssrc");
        if (ssrc_val) {
            audio_source_id = static_cast<int32_t>(ssrc_val->asInt(0));
        }
    } catch (...) {}
    if (audio_source_id == 0) {
        audio_source_id = 1;
    }

    Json join_params = Json::objectOf({
        {"@type", Json("groupCallJoinParameters")},
        {"audio_source_id", Json(static_cast<int64_t>(audio_source_id))},
        {"payload", Json(local_sdp)},
        {"is_muted", Json(false)},
        {"is_my_video_enabled", Json(video)},
    });
    Json req = Json::objectOf({
        {"@type", Json("joinVideoChat")},
        {"group_call_id", Json(static_cast<int64_t>(group_call_id))},
        {"participant_id", Json(nullptr)},
        {"join_parameters", join_params},
        {"invite_hash", Json("")},
    });
    Json resp = client.call(req, 30.0);
    if (resp.isNull()) {
        error = "joinVideoChat timed out for group call " +
                std::to_string(group_call_id);
        return "";
    }
    const Json* type = resp.find("@type");
    if (type && type->asString() == "error") {
        const Json* msg = resp.find("message");
        error = "joinVideoChat failed: " +
                (msg ? msg->asString() : std::string("?"));
        return "";
    }
    // joinVideoChat returns Text; .text is the remote transport payload
    // for tgcalls (td_api.tl: "Returns join response payload for tgcalls").
    const Json* text = resp.find("text");
    if (!text || text->asString().empty()) {
        error = "joinVideoChat returned no remote payload (type: " +
                (type ? type->asString() : std::string("?")) + ")";
        return "";
    }
    return text->asString();
}

TdLibClient* Dispatcher::assistantClientFor(
    const std::string& assistant_id) {
    if (assistant_id.empty() || assistant_id == "assistant")
        return &assistant_;
    if (pool_) return pool_->assistantById(assistant_id);
    return nullptr;
}

int Dispatcher::assistantIndexFor(const std::string& assistant_id) const {
    if (assistant_id.empty() || assistant_id == "assistant") return 0;
    const std::string prefix = "assistant-";
    if (assistant_id.rfind(prefix, 0) == 0) {
        try {
            int n = std::stoi(assistant_id.substr(prefix.size()));
            if (n >= 2 && n <= 10) return n - 1;
        } catch (...) {
        }
    }
    return -1;
}

bool Dispatcher::doJoinVideoChat(int64_t chat_id,
                                 const std::string& local_sdp,
                                 Json& response_out, std::string& error,
                                 bool video) {
    return doJoinVideoChat(chat_id, local_sdp, "", response_out, error,
                           video);
}

bool Dispatcher::doJoinVideoChat(int64_t chat_id,
                                 const std::string& local_sdp,
                                 const std::string& assistant_id,
                                 Json& response_out, std::string& error,
                                 bool video) {
    TdLibClient* client = assistantClientFor(assistant_id);
    if (!client) {
        error = "unknown assistant_id " + assistant_id +
                " (pool not configured for it)";
        return false;
    }
    if (!client->available()) {
        error = "assistant session unavailable: " + client->lastError();
        return false;
    }
    if (!client->authorized()) {
        error = "assistant session not authorized: " +
                client->lastError();
        return false;
    }
    // Membership first (with join recovery): joining a VC in a
    // chat this assistant is not in is the common failure, and
    // the recovery (invite refetch / approve / leave-inactive /
    // flood handling) belongs here, not in a backend retry loop.
    int index = assistantIndexFor(assistant_id);
    int64_t account = index >= 0 ? assistantAccountId(index) : 0;
    if (account == 0 && index == 0) account = assistant_id_;
    if (account != 0) {
        std::string ensure_err;
        if (!ensureAssistantClient(*client, account, chat_id,
                                   ensure_err)) {
            error = ensure_err;
            return false;
        }
    }
    // Resolve the chat's video chat; create one when none exists.
    int32_t gcid = groupCallId(*client, chat_id, error);
    if (gcid < 0) return false;
    if (gcid == 0) {
        gcid = createVideoChat(*client, chat_id, "Parlay", error);
        if (gcid == 0) return false;
    }
    std::string remote =
        joinVideoChat(*client, gcid, local_sdp, video, error);
    if (remote.empty()) return false;
    response_out = Json::objectOf(
        {{"remote_sdp", Json(remote)},
         {"group_call_id", Json(static_cast<int64_t>(gcid))},
         {"assistant_id",
          Json(assistant_id.empty() ? std::string("assistant")
                                    : assistant_id)}});
    // Route assistant participant updates for this call to the
    // chat (live-voice speaker detection).
    group_call_chats_[gcid] = chat_id;
    setCallActive(chat_id, true);
    return true;
}



// --- handlers: start / help -------------------------------------------------
void Dispatcher::onStart(const CommandContext& ctx) {
    int64_t uid = ctx.message.from.id;
    if (isBlUser(uid)) {
        reply(ctx, "You are blocked from using Parlay.");
        return;
    }
    if (isPrivate(ctx)) {
        // Step 5: /start in DM is private-delivery consent for
        // Compass (Parlay bot_dm_consent). Best-effort: a down
        // backend must not break /start; /compass on re-checks.
        vcCall(ctx, "compass.consent",
               Json::objectOf({{"user_id", Json(uid)},
                               {"eligible", Json(true)}}));
        // Step 4: starting the bot in DM is also consent for room
        // companion DMs (re-entry approvals); failure never breaks
        // /start.
        ipc_.post("listenroom.dm_consent",
                  Json::objectOf({{"user_id", Json(uid)},
                                  {"eligible", Json(true)}}),
                  10);
        if (!store_.sismember("users", std::to_string(uid))) {
            store_.sadd("users", std::to_string(uid));
            logToLogger("New user: " + std::to_string(uid));
        }
    } else {
        if (!store_.sismember("chats", std::to_string(ctx.message.chat.id))) {
            store_.sadd("chats", std::to_string(ctx.message.chat.id));
            logToLogger("Bot added to chat " +
                        std::to_string(ctx.message.chat.id));
        }
    }
    std::string arg = lowerStr(trim(ctx.args));
    // Inline deep link: /start spotify----{id} (§13 lemonic) — the
    // [Open in Parlay Bot] button on an inline search result. The
    // id is case-sensitive (yt:/lemonic: ids), so the raw args are
    // used, not the lowercased arg above.
    std::string raw_arg = trim(ctx.args);
    if (raw_arg.rfind("spotify----", 0) == 0) {
        std::string track_id = raw_arg.substr(11);
        if (!track_id.empty()) {
            deepLinkDownload(ctx, track_id);
            return;
        }
    }
    // Deep links: /start help | /start pm_help -> the help menu.
    if (arg == "help" || arg == "pm_help") {
        replyKb(ctx, isPrivate(ctx) ? helpMenuText()
                                     : std::string(ui_texts::kHelpGroup),
                ui_texts::helpMenuKeyboard());
        return;
    }
    // feel-me inbox deep link: /start inbox_<nick> (TODO1-D).
    if (arg.rfind("inbox_", 0) == 0) {
        auto target = store_.get("inboxtok:" + arg.substr(6));
        if (target) {
            int64_t target_id = 0;
            try { target_id = std::stoll(*target); } catch (...) {}
            if (target_id == uid) {
                reply(ctx, "That is your own inbox link.");
                return;
            }
            if (target_id != 0) {
                store_.set("sharetarget:" + std::to_string(uid),
                           std::to_string(target_id));
                reply(ctx, "Send one song (audio/voice) and it will "
                           "reach this person anonymously. Send "
                           "\"cancel\" to stop.");
                return;
            }
        }
        reply(ctx, "That inbox link is off or expired.");
        return;
    }
    // Share deep link: /start share_<token> (share-rust mints
    // share_…) — also accept the hyphen form the inventory writes.
    if (arg.rfind("share_", 0) == 0 || arg.rfind("share-", 0) == 0) {
        std::string token = arg.substr(6);
        if (!token.empty()) {
            // (1) A token the core minted at /share time maps to the
            // link owner: the send-music flow.
            auto target = store_.get("sharetok:" + token);
            if (target) {
                int64_t target_id = 0;
                try {
                    target_id = std::stoll(*target);
                } catch (...) {
                }
                if (target_id != 0) {
                    if (target_id == uid) {
                        replyHtml(ctx, ui_texts::kShareSelf);
                        return;
                    }
                    store_.setExpiring("sharetarget:" + std::to_string(uid),
                               std::to_string(target_id), 900);
                    InlineKeyboard kb = {{InlineButton::callback(
                        ui_texts::kShareCancel, ui_texts::kCbClose)}};
                    replyKb(ctx,
                            ui_texts::fmt(ui_texts::kShareSendPrompt,
                                          {{"name", ui_texts::htmlEscape(
                                                         tg_.getUserMention(
                                                             target_id))}}),
                            kb);
                    return;
                }
            }
            // (2) Otherwise it is a track token: resolve it via
            // the backend (share.resolve) and present the track.
            IpcResult r = ipc_.get("/v1/share/" + token, 15);
            if (r.ok) {
                const Json* track = r.data.find("track");
                if (track) {
                    ui_texts::CardTrack ct =
                        cardTrack(*track, "");
                    replyHtml(ctx,
                              ui_texts::fmt(
                                  ui_texts::kShareTrackOpened,
                                  {{"track", ui_texts::trackLink(ct)},
                                   {"title",
                                    track->find("title")
                                        ? track->find("title")->asString()
                                        : ""}}));
                    return;
                }
            }
            replyHtml(ctx, ui_texts::kShareInvalidLink);
            return;
        }
    }
    if (isPrivate(ctx)) {
        // The navidrome private-bot notice only applies when Parlay
        // runs in private mode; there is no such config yet, so the
        // normal start card is shown (kPrivateBotNotice is kept in
        // ui_texts.hpp for that mode — see phase9/port-core.md).
        if (!cfg_.start_img.empty() &&
            rich::isUsableInputFile(cfg_.start_img)) {
            // Rich HTML + declared media (addMedia); classic start
            // text + styled keyboard as fallback.
            replyRich(ctx, rich_ui::htmlPhotoCard(
                               startPmText(ctx.message.from), cfg_.start_img,
                               ui_texts::startPmKeyboard(
                                   bot_username_, cfg_.updates_url,
                                   cfg_.support_url, cfg_.source_url),
                               startPmText(ctx.message.from)));
        } else if (!cfg_.start_img.empty()) {
            replyPhoto(ctx, cfg_.start_img, startPmText(ctx.message.from),
                       ui_texts::startPmKeyboard(
                           bot_username_, cfg_.updates_url, cfg_.support_url,
                           cfg_.source_url));
        } else {
            replyKb(ctx, startPmText(ctx.message.from),
                    ui_texts::startPmKeyboard(bot_username_, cfg_.updates_url,
                                              cfg_.support_url,
                                              cfg_.source_url));
        }
        return;
    }
    replyKb(ctx, ui_texts::kStartGroup,
            ui_texts::startGroupKeyboard(cfg_.updates_url, cfg_.support_url));
}

void Dispatcher::onHelp(const CommandContext& ctx) {
    // /help works in group and DM alike: same rich sections card.
    if (isGroup(ctx) && trim(ctx.args).empty()) {
        replyKb(ctx, ui_texts::kHelpGroup, ui_texts::helpMenuKeyboard());
        return;
    }
    std::string arg = lowerStr(trim(ctx.args));
    if (!arg.empty()) {
        // /help <topic> or /help <command>: topic pages first, then
        // the per-command table (§3).
        std::string topic_text = ui_texts::fmt(
            ui_texts::helpTopicText(arg),
            {{"bot", ui_texts::htmlEscape(bot_username_)}});
        if (!topic_text.empty()) {
            replyKb(ctx, topic_text, ui_texts::helpTopicKeyboard());
            return;
        }
        const ui_texts::CmdHelp* h = ui_texts::findCmdHelp(arg);
        if (h) {
            replyHtml(ctx, ui_texts::perCommandHelpText(h->cmd));
            return;
        }
        replyHtml(ctx, ui_texts::fmt(ui_texts::kHelpUnknownCmd,
                                     {{"cmd", ui_texts::htmlEscape(arg)}}));
        return;
    }
    replyKb(ctx, helpMenuText(), ui_texts::helpMenuKeyboard());
}

// --- handlers: playback ------------------------------------------------------
void Dispatcher::onPlay(const CommandContext& ctx) {
    bool cmd_video = ctx.command == "vplay" ||
                     ctx.command == "vplayforce";
    if (!isGroup(ctx)) {
        if (cmd_video) {
            // Video playback needs a group voice chat; never
            // silently downgrade /vplay to an audio search.
            replyHtml(ctx,
                      "<b>Video needs a group voice chat.</b>\n"
                      "Use <code>/vplay</code> in a group with an "
                      "active voice chat — it streams the exact "
                      "video at up to 720p.");
            return;
        }
        // DM /play: search + preview here; playback itself needs a
        // group voice chat (or a room). Never a bare refusal.
        std::string q = trim(ctx.args);
        if (q.empty()) {
            replyKb(ctx,
                    "<h2>Play</h2>\n\nSend <code>/play &lt;song&gt;</code> "
                    "and I will find it here. To hear it, add me to a "
                    "group voice chat or open a listening room.",
                    {{InlineButton::callback("Help & Commands",
                                             ui_texts::kCbHelpMain,
                                             ButtonStyle::Primary)}});
            return;
        }
        onSearch(ctx);
        return;
    }
    // Flags: -f (force) -v (video) -s (shuffle, playplaylist only).
    // -v / vplay: exact-id 720p video in the VC (backend
    // vc.play video=true); failure is honest, never audio.
    auto words = splitArgs(ctx.args);
    bool flag_f = false;
    bool flag_v = false;
    std::string query;
    for (const auto& w : words) {
        if (w == "-f") flag_f = true;
        else if (w == "-v") flag_v = true;
        else if (w == "-s") { /* shuffle: only for /playplaylist */
        } else {
            if (!query.empty()) query += " ";
            query += w;
        }
    }
    // `force` is core-side only (stop-then-play below): it is NOT
    // sent in the play body (§10-D13 — the contract lists no
    // `force` field, and the backend ignores unknown fields).
    bool force = flag_f ||
                 ctx.command == "playforce" || ctx.command == "vplayforce";
    bool play_next = ctx.command == "playnext";
    // Index form: /playnext 3 or /playforce 3 (unquoted number = pending position)
    if((play_next||force)&&query.size()>=1&&query.find_first_not_of("0123456789")==std::string::npos){
        if(!playAllowed(ctx,force)) return;
        int64_t pos=std::stoll(query)-1; int64_t chat=vcTarget(ctx);
        Json qb=Json::objectOf({{"chat_id",Json(chat)},{"action",Json("list")}});
        IpcResult qr=vcCall(ctx,"queue",qb); const Json* items=qr.ok?qr.data.find("queue"):nullptr;
        if(!items||pos<0||pos>=(int64_t)items->size()){reply(ctx,"No song at position "+query+" in pending.");return;}
        const Json& item=items->asArray()[(size_t)pos]; const Json* tr=item.find("track"); std::string tid=tr&&tr->find("id")?tr->find("id")->asString():""; std::string title=tr&&tr->find("title")?tr->find("title")->asString():"";
        if(force){ if(!ensureAssistant(ctx,chat))return; IpcResult r=vcCall(ctx,"queue",Json::objectOf({{"chat_id",Json(chat)},{"action",Json("force")},{"position",Json(pos)},{"track_id",Json(tid)}})); if(!r.ok){replyError(ctx,r);return;} setCallActive(chat,true); reply(ctx,"Playing "+title); return; }
        IpcResult r=vcCall(ctx,"queue",Json::objectOf({{"chat_id",Json(chat)},{"action",Json("move_to_front")},{"position",Json(pos)},{"track_id",Json(tid)}})); if(!r.ok){replyError(ctx,r);return;} store_.del("queue_shuffled:"+std::to_string(chat)); reply(ctx,title+" will play next."); return;
    }
    if(query.size()>=2&&query.front()=='"'&&query.back()=='"') query=query.substr(1,query.size()-2);
    bool video = flag_v || cmd_video;
    // Reply-to media (or media sent with the command as its caption):
    // /play on a replied audio/video/voice/video_note/document plays
    // that Telegram file (source "file"). The core downloads it via
    // the TDLib bot session and hands the local path to the backend
    // with vc.play_file (§3.3) — the file is never re-uploaded over
    // UDS. No query is needed.
    if (query.empty() && ctx.command != "playplaylist") {
        std::string file_id, title, kind;
        if (ctx.message.has_reply_media) {
            file_id = ctx.message.reply_media_file_id;
            title = ctx.message.reply_media_title;
            kind = ctx.message.reply_media_kind;
        } else if (ctx.message.has_media) {
            file_id = ctx.message.media_file_id;
            title = ctx.message.media_title;
            kind = ctx.message.media_kind;
        }
        if (!file_id.empty()) {
            if (video) {
                // Replied-file video streaming is not wired;
                // refuse honestly instead of playing audio only.
                replyHtml(ctx,
                          "<b>Replied-file video is not supported "
                          "yet.</b>\nUse <code>/vplay &lt;YouTube "
                          "link or name&gt;</code> for 720p video, "
                          "or <code>/play</code> on the reply for "
                          "audio.");
                return;
            }
            if (!playAllowed(ctx, force)) return;
            if (!ensureAssistant(ctx, vcTarget(ctx))) return;
            // The replied-file path issues its own backend IPC
            // (vc.play_file) and its own telemetry line.
            playRepliedFile(ctx, file_id, title, kind, force);
            return;
        }
        // Bare /play (item 9, TgMusicBot play.go:138): an admin in
        // an idle group plays their profile audios. Any miss
        // (non-admin, call active, no profile tracks) falls
        // through to the usage reply below.
        if (playProfileAudios(ctx, force)) return;
        emitDispatchToIpc(telemetry::nowUs() - receiptUs(ctx), -1, -1,
                          vcTarget(ctx), false, "no_query");
        replyHtml(ctx, ui_texts::fmt(ui_texts::kNoSongQuery,
                                     {{"cmd", "/play"}}));
        return;
    }
    if (!playAllowed(ctx, force)) return;
    if (ctx.via_channel && chatRtField(ctx.message.chat.id, "cplay", "0") == "0") {
        reply(ctx, "No channel linked. Use /channelplay first.");
        return;
    }
    if (!ensureAssistant(ctx, vcTarget(ctx))) return;
    // Duration limit (NoxBeats DURATION_LIMIT, default 60 min): enforced
    // on the resolved track after the play call when the engine reports
    // duration_sec; a too-long track is stopped right away.
    // playforce: backend ForcePlay replaces current only, pending preserved.
    // Never vc.stop here (stop clears whole queue).
    // What was playing before this call: a play that lands while
    // something is already playing queues the new track instead, and
    // the reply is the queued card (§4), not the now-playing card.
    Json np_before, track_before;
    bool was_active = nowPlaying(vcTarget(ctx), np_before, track_before);
    std::string old_id =
        track_before.find("id") ? track_before.find("id")->asString() : "";
    // Async status flow (NoxBeats/TgMusicBot/Parvati): the status
    // message goes out NOW, before any resolve, and the blocking
    // vc.play runs on a worker thread while the main thread keeps
    // pumping — so backend PlayProgress events edit the status live
    // and the chat never stares at silence. The s-alias silent
    // plays keep the legacy synchronous path: silence covers the
    // success outcome, and a status message would be visible output.
    if (!ctx.silent_success) {
        int64_t status_id = sendPlayStatus(
            ctx, vcTarget(ctx),
            ui_texts::nextPlayAckEmoji(vcTarget(ctx)));
        if (status_id > 0) {
            Json body = vcPlayBody(vcTarget(ctx), trim(query),
                                   ctx.message.from.id, status_id,
                                   video, force, play_next);
            startPlayWorker(ctx, std::move(body), vcTarget(ctx),
                            status_id, query, was_active, old_id);
            return;
        }
        // Status send failed: fall through to the synchronous path
        // below (its own replies surface errors as before).
    }
    Json body = vcPlayBody(vcTarget(ctx), trim(query),
                           ctx.message.from.id, 0, video, force, play_next);
    // Phase 1 telemetry: dispatch -> IPC POST issued, and POST
    // issued -> response received. "POST issued" is measured at the
    // vcCall entry (the core handing the play to the IPC layer); the
    // UDS round-trip runs inside vcCall, so it falls in
    // post_to_response_us; the total is exact either way. The line
    // fires whether the backend answers or not (ok=0 + error).
    const int64_t t_post = telemetry::nowUs();
    IpcResult r = vcCall(ctx, "play", body);
    const int64_t t_resp = telemetry::nowUs();
    emitDispatchToIpc(t_resp - receiptUs(ctx), t_post - receiptUs(ctx),
                      t_resp - t_post, vcTarget(ctx), r.ok,
                      r.ok ? ""
                           : r.error_code + ": " + r.error_message);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    finishPlay(ctx, vcTarget(ctx), r, query, was_active, old_id);
}

// The blocking vc.play runs here, on a worker thread — never on the
// main thread, which must keep pumping TDLib updates and backend
// events. IpcClient::call is multiplexed by request_id with its
// writes serialized, so a call from this thread is safe while the
// main thread makes its own calls. Nothing here touches TDLib or
// the store: the outcome is handed to the main thread, which
// renders it (finishPlay) exactly once.
void Dispatcher::startPlayWorker(CommandContext ctx, Json body,
                                 int64_t chat, int64_t status_id,
                                 std::string query, bool was_active,
                                 std::string old_id) {
    int64_t receipt = receiptUs(ctx);
    workers_.launch([this, ctx, body, chat, status_id, query, was_active,
                 old_id, receipt] {
        const int64_t t_post = telemetry::nowUs();
        IpcResult r = vcCall(ctx, "play", body);
        const int64_t t_resp = telemetry::nowUs();
        std::lock_guard<std::mutex> lk(work_mu_);
        pending_work_.push_back(
            [this, ctx, r, chat, status_id, query, was_active, old_id,
             t_post, t_resp, receipt] {
                emitDispatchToIpc(t_resp - receipt, t_post - receipt,
                                  t_resp - t_post, chat, r.ok,
                                  r.ok ? "" : r.error_code + ": " +
                                                 r.error_message);
                if (!r.ok) {
                    // Honest error in place on the status message
                    // (no owner DM: the failure is already shown to
                    // the user). If the edit fails (message gone),
                    // reply separately — never a silent drop.
                    // Clean user-facing card; raw engine text only
                    // inside Details (replyError). Never edit the
                    // status into a raw "Service error (...)" dump.
                    if (!editPlayStatusError(chat, status_id, r)) {
                        dropPlayStatus(chat, status_id);
                        replyError(ctx, r);
                    }
                    return;
                }
                finishPlay(ctx, chat, r, query, was_active, old_id,
                           status_id);
            });
    });
}

// --- shared vc.play / vc.play_file rendering -------------------------------
// The vc.play and vc.play_file responses are the same shape
// ({now_playing}, plus the `queued` superset field), so both handlers
// share this tail. `r` must be ok — the caller reports the backend
// error itself.
Json Dispatcher::vcPlayBody(int64_t chat, const std::string& query,
                            int64_t requested_by,
                            int64_t play_status_id, bool video, bool force, bool play_next) {
    // §4.4: the room carries the chat's stored speed/bass on every
    // play (record-only until the Phase 5 DSP); the backend reads
    // them off this body. No `force` field (§10-D13); `video`
    // rides only for /vplay (exact-id 720p, never audio).
    // `play_status_id` (when > 0) is echoed by the backend in its
    // PlayProgress events so the core can route them to the right
    // in-flight /play status message; the backend ignores unknown
    // fields, so omitting it elsewhere changes nothing.
    Json body = Json::objectOf({
        {"chat_id", Json(chat)},
        {"query", Json(query)},
        {"requested_by", Json(requested_by)},
        {"speed", Json(chatRtSpeedField(chat))},
        {"bass", Json(static_cast<int64_t>(chatRtIntField(chat, "bass", 0)))},
    });
    if (play_status_id > 0)
        body.set("play_status_id", Json(play_status_id));
    if (video) body.set("video", Json(true));
    if (force) body.set("force", Json(true));
    if (play_next) body.set("play_next", Json(true));
    return body;
}

void Dispatcher::finishPlay(const CommandContext& ctx, int64_t chat,
                            const IpcResult& r, const std::string& query,
                            bool was_active, const std::string& old_id,
                            int64_t status_msg_id) {
    const Json* np = r.data.find("now_playing");
    Json now = np ? *np : r.data;
    const Json* track = now.find("track");
    if (track) {
        int64_t dur =
            track->find("duration_sec") ? track->find("duration_sec")->asInt() : 0;
        if (dur > 0 && dur > cfg_.duration_limit_min * 60) {
            vcCall(ctx, "skip",
                   Json::objectOf({{"chat_id", Json(chat)}}));
            if (status_msg_id > 0) {
                // Too long: the status message becomes the refusal.
                if (!editPlayStatus(
                        chat, status_msg_id,
                        ui_texts::playTooLongText(cfg_.duration_limit_min),
                        InlineKeyboard{}, true)) {
                    dropPlayStatus(chat, status_msg_id);
                    replyHtml(ctx, ui_texts::playTooLongText(
                                       cfg_.duration_limit_min));
                } else {
                    clearPlayStatus(chat, status_msg_id);
                }
            } else {
                replyHtml(ctx,
                          ui_texts::playTooLongText(cfg_.duration_limit_min));
            }
            return;
        }
    }
    // The backend's play is the play: it owns the call and the audio,
    // so a successful vc.play means the track is really playing — no
    // core-side attach step exists any more. On failure the exact
    // backend error was already reported above, never a "Now playing"
    // over a silent call. The backend accepted the play, so it is in
    // the call for this chat: record that (the /pause-style gates read
    // it); /stop and the TrackEnded/QueueEmpty events clear it.
    setCallActive(chat, true);
    if (track) {
        setChatRtField(chat, "last_track",
                     track->find("title") ? track->find("title")->asString() : "");
        store_.set("last_requester_name:" + std::to_string(chat),
                   displayName(ctx.message.from));
        store_.set("last_requester_id:" + std::to_string(chat),
                   std::to_string(ctx.message.from.id));
    }
    // The per-chat logger_on field was never written anywhere (only
    // the global logger_on key is, by /logger) — the read is dropped
    // with the Q7 rewire; the global key stays the toggle.
    if (store_.get("logger_on") == std::optional<std::string>("1"))
        logToLogger("Play in " + std::to_string(chat) + ": " +
                    (track && track->find("title")
                         ? track->find("title")->asString()
                         : query));
    // Queued or playing? The backend says so outright ("queued":
    // true); it also queues whenever something was already playing
    // and the current track did not change.
    bool queued = false;
    if (const Json* q = r.data.find("queued")) queued = q->asBool();
    if (!queued && was_active && track) {
        std::string new_id =
            track->find("id") ? track->find("id")->asString() : "";
        queued = !old_id.empty() && new_id == old_id;
    }
    if (queued) {
        // The new track is the tail of the waiting queue: render the
        // queued card for it (Yukki §4) with the Play Now button.
        // The queue list is waiting-only (§1.7), so the tail's
        // display position is the list size.
        Json qbody = Json::objectOf({
            {"chat_id", Json(chat)},
            {"action", Json("list")},
        });
        IpcResult qr = vcCall(ctx, "queue", qbody);
        const Json* items = qr.ok ? qr.data.find("queue") : nullptr;
        if (items && items->size() > 0) {
            size_t qidx=items->size()-1; std::string qid=r.data.find("queued_track_id")?r.data.find("queued_track_id")->asString():"";
            for(size_t i=0;i<items->size();++i){const Json* tt=items->asArray()[i].find("track"); if(tt&&tt->find("id")&&tt->find("id")->asString()==qid){qidx=i;break;}}
            const Json& last = items->asArray()[qidx];
            const Json* lt = last.find("track");
            if (lt) {
                int64_t by = last.find("requested_by")
                                 ? last.find("requested_by")->asInt()
                                 : ctx.message.from.id;
                ui_texts::CardTrack ct = cardTrack(*lt, by);
                std::string text = ui_texts::queuedText(
                    static_cast<int>(qidx+1), ct);
                std::string thumb = effectiveThumb(chat, trackThumb(lt));
                InlineKeyboard kb = ui_texts::queuedKeyboard(chat, ct.token);
                // s-alias: the queueing itself still happens (the
                // backend accepted it); only the success card is
                // suppressed. Errors above stay visible.
                if (!ctx.silent_success) {
                    if (status_msg_id > 0) {
                        // Text card: the status message BECOMES the
                        // queued card (same text + keyboard, no
                        // second message). A photo card cannot be
                        // edited into a text message, so the thumb
                        // path below drops the status and sends the
                        // existing photo card instead. The queued
                        // card is NOT recorded as the now-playing
                        // card (queue-port Tier 3, item 22): the
                        // queued reply edits only the /play message,
                        // and the recorded card stays the track that
                        // is actually playing, so a later advance
                        // refreshes the right message.
                        if (editPlayStatus(chat, status_msg_id, text, kb,
                                           true)) {
                            recordQueueCard(chat, ct.token,
                                            status_msg_id, ct.title);
                            clearPlayStatus(chat, status_msg_id);
                            deleteCommandMessage(ctx);
                            return;
                        }
                        dropPlayStatus(chat, status_msg_id);
                    }
                    if (!thumb.empty() && thumbnailsOn(chat)) {
                        int64_t pid =
                            replyPhoto(ctx, thumb, text, kb, false);
                        if (pid > 0) {
                            recordQueueCard(chat, ct.token, pid,
                                            ct.title);
                            deleteCommandMessage(ctx);
                            return;
                        }
                    }
                    recordQueueCard(chat, ct.token,
                                    replyKb(ctx, text, kb), ct.title);
                } else if (status_msg_id > 0) {
                    // Silent success: no card at all — drop the status.
                    dropPlayStatus(chat, status_msg_id);
                }
                deleteCommandMessage(ctx);
                return;
            }
        }
        // Queue list unavailable: the current track is still what
        // is playing, so show its card (the queued track is visible
        // in /queue). Never claim the queued track is playing.
        if (!ctx.silent_success)
            finishNowPlayingCard(ctx, chat, now, "Now playing",
                                 status_msg_id);
        else if (status_msg_id > 0)
            dropPlayStatus(chat, status_msg_id);
        deleteCommandMessage(ctx);
        return;
    }
    std::string state_line = "Now playing";
    if (chatRtIntField(chat, "muted", 0))
        state_line += "\n(muted — use /unmute)";
    if (!ctx.silent_success)
        finishNowPlayingCard(ctx, chat, now, state_line, status_msg_id);
    else if (status_msg_id > 0)
        dropPlayStatus(chat, status_msg_id);
    deleteCommandMessage(ctx);
}

// Render the now-playing card for a finished /play. With a status
// message and no thumbnail, the status is edited into the text card
// (same renderer as sendNowPlayingCard's text path); with a
// thumbnail, a text message cannot become a photo, so the status is
// dropped and the existing card is sent. Without a status message,
// the card is sent as before.
void Dispatcher::finishNowPlayingCard(const CommandContext& ctx,
                                      int64_t chat, const Json& now,
                                      const std::string& state_line,
                                      int64_t status_msg_id) {
    (void)ctx;
    if (status_msg_id <= 0) {
        sendNowPlayingCard(chat, now, state_line);
        return;
    }
    // Edit the emoji ack into the Now Playing card in place —
    // rich edit carries the thumbnail block, so no second bubble
    // and no delete+send (user order 2026-12-12). Fall back to a
    // text edit, and only then to drop+send.
    const Json* track = now.find("track");
    std::string text;
    InlineKeyboard kb;
    ui_texts::CardTrack ct;
    std::string norm;
    if (track && nowPlayingCardParts(chat, now, state_line, text, kb,
                                     ct, norm)) {
        std::string thumb = effectiveThumb(chat, trackThumb(track));
        std::string requester;
        auto rn = store_.get("last_requester_name:" +
                             std::to_string(chat));
        requester = rn ? *rn : "";
        ui_texts::CardTrack rct = ct;
        if (!requester.empty()) rct.requester = requester;
        bool paused = false;
        if (const Json* pp = now.find("paused")) paused = pp->asBool();
        if (const Json* pp = now.find("is_paused")) paused = pp->asBool();
        if (thumb.empty() || rich::isUsableInputFile(thumb)) {
            rich_ui::RichCard card = rich_ui::nowPlayingCard(
                rct, norm, thumbnailsOn(chat) ? thumb : std::string(),
                paused, kb, text);
            std::string err;
            if (card.ok &&
                tg_.editRichMessage(chat, status_msg_id, card.message,
                                    card.keyboard, &err)) {
                recordCard(chat, status_msg_id, false);
                std::string track_id =
                    track->find("id") ? track->find("id")->asString()
                                      : "";
                reportCardId(chat, track_id, status_msg_id);
                clearPlayStatus(chat, status_msg_id);
                return;
            }
            std::cerr << "[play] rich ack edit failed in chat " << chat
                      << ": " << err << "; text edit\n";
        }
        if (editPlayStatus(chat, status_msg_id, text, kb, true)) {
            recordCard(chat, status_msg_id, false);
            clearPlayStatus(chat, status_msg_id);
            return;
        }
    }
    dropPlayStatus(chat, status_msg_id);
    sendNowPlayingCard(chat, now, state_line);
}

// --- /play from a replied-to Telegram file ----------------------------------
// The file is downloaded via the TDLib bot session, then handed to
// the backend with vc.play_file (§3.3, §9-E12): the core already has
// the file on disk, so the action carries a path, not bytes (the UDS
// frame cap is 16 MiB). Duration is unknown for replied media, so it
// is omitted (0 when unknown). Play-now-if-idle else enqueue, exactly
// like vc.play — the backend takes ownership of the file.
bool Dispatcher::playRepliedFile(const CommandContext& ctx,
                                 const std::string& file_id,
                                 const std::string& title,
                                 const std::string& kind, bool force) {
    int64_t chat = vcTarget(ctx);
    // Status first, as for a query play: the download is the slow
    // step, and it must run on the main thread (TDLib calls are
    // main-thread-only), so the status message is what makes the
    // wait visible. Silent plays skip the status (legacy path).
    int64_t status_id = 0;
    if (!ctx.silent_success)
        status_id = sendPlayStatus(ctx, chat,
                                   ui_texts::nextPlayAckEmoji(chat));
    std::string saved, err;
    if (!tg_.downloadFile(file_id, cfg_.data_dir + "/replied", saved, err)) {
        if (status_id > 0) {
            if (!editPlayStatus(
                    chat, status_id,
                    "<b>Could not play that</b>\nTry again in a "
                    "moment, or play another song.\n<details>"
                    "<summary>Details</summary>" +
                        ui_texts::htmlEscape(err) + "</details>",
                    InlineKeyboard{}, true)) {
                dropPlayStatus(chat, status_id);
                reply(ctx, "Could not fetch the replied file: " + err);
            } else {
                clearPlayStatus(chat, status_id);
            }
        } else {
            reply(ctx, "Could not fetch the replied file: " + err);
        }
        return false;
    }
    std::string track_title = title.empty() ? "Replied file" : title;
    setChatRtField(chat, "last_track", track_title);
    // What was playing before this call: a play_file that lands while
    // something is already playing queues the file instead, and the
    // reply is the queued card (§4), not the now-playing card.
    Json np_before, track_before;
    bool was_active = nowPlaying(chat, np_before, track_before);
    std::string old_id =
        track_before.find("id") ? track_before.find("id")->asString() : "";
    Json body = Json::objectOf({
        {"chat_id", Json(chat)},
        {"file_path", Json(saved)},
        {"file_id", Json(file_id)},
        {"title", Json(track_title)},
        {"kind", Json(kind)},
        {"requested_by", Json(ctx.message.from.id)},
        {"force", Json(force)},
    });
    // The file is local now; the remaining work is the voice join.
    // (vc.play_file stays synchronous: it is record + join, no
    // resolve, and the JoinRequest handshake already runs on its own
    // worker thread — a status edit here is visible before the call.)
    const int64_t t_post = telemetry::nowUs();
    IpcResult r = vcCall(ctx, "vc.play_file", body);
    const int64_t t_resp = telemetry::nowUs();
    emitDispatchToIpc(t_resp - receiptUs(ctx), t_post - receiptUs(ctx),
                      t_resp - t_post, chat, r.ok,
                      r.ok ? ""
                           : r.error_code + ": " + r.error_message);
    if (!r.ok) {
        if (status_id > 0) {
            if (!editPlayStatusError(chat, status_id, r)) {
                dropPlayStatus(chat, status_id);
                replyError(ctx, r);
            }
        } else {
            replyError(ctx, r);
        }
        return false;
    }
    finishPlay(ctx, chat, r, track_title, was_active, old_id, status_id);
    return true;
}

void Dispatcher::onPause(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    if (!callActive(vcTarget(ctx))) {
        reply(ctx, "Nothing is playing.");
        return;
    }
    Json body = Json::objectOf({{"chat_id", Json(vcTarget(ctx))}});
    IpcResult r = vcCall(ctx, "pause", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* np = r.data.find("now_playing");
    Json state = np ? *np : r.data;
    std::string state_line = ui_texts::kCtlPaused;
    // The backend owns the call and the audio: its pause is the
    // pause. No core-side voice step remains.
    if (!ctx.silent_success) {
        if (state.find("track"))
            editNowPlayingCard(vcTarget(ctx), state);
        else
            replyHtml(ctx, state_line);
    }
    // TODO1-D timed pause: /pause 5m auto-resumes (Arc room_state).
    int secs = parseDurationSec(trim(ctx.args));
    if (secs > 0) {
        scheduleRevert(vcTarget(ctx), "pause", secs);
        reply(ctx, "Auto-resume in " + trim(ctx.args) + ".");
    }
}

void Dispatcher::onResume(const CommandContext& ctx) {
    reverts_.erase(vcTarget(ctx));  // manual resume cancels auto-revert
    if (!canManageVc(ctx)) return;
    if (!callActive(vcTarget(ctx))) {
        reply(ctx, "Nothing is playing.");
        return;
    }
    Json body = Json::objectOf({{"chat_id", Json(vcTarget(ctx))}});
    IpcResult r = vcCall(ctx, "resume", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* np = r.data.find("now_playing");
    Json state = np ? *np : r.data;
    std::string state_line = ui_texts::kCtlResumed;
    // Mirror of onPause: the backend's resume is the resume.
    if (!ctx.silent_success) {
        if (state.find("track"))
            editNowPlayingCard(vcTarget(ctx), state);
        else
            replyHtml(ctx, state_line);
    }
}

void Dispatcher::onSkip(const CommandContext& ctx) {
    static std::map<int64_t,int64_t> last_skip;
    int64_t now_s = (int64_t)std::time(nullptr);
    if (now_s - last_skip[vcTarget(ctx)] < 3) return;
    last_skip[vcTarget(ctx)] = now_s;
    if (!canManageVc(ctx)) return;
    if (!callActive(vcTarget(ctx))) {
        reply(ctx, "Nothing is playing.");
        return;
    }
    Json body = Json::objectOf({{"chat_id", Json(vcTarget(ctx))}});
    IpcResult r = vcCall(ctx, "skip", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* np = r.data.find("now_playing");
    const Json* track = np ? np->find("track") : nullptr;
    if (np && track && !track->isNull()) {
        // The backend moved to a new track and owns its audio: render
        // the new card. A backend failure would already have been
        // reported above via replyError.
        if (!ctx.silent_success)
            editNowPlayingCard(vcTarget(ctx), *np);
    } else {
        // Queue empty: the backend stopped, so the call is inactive.
        setCallActive(vcTarget(ctx), false);
        if (!ctx.silent_success)
            reply(ctx, "Skipped — the queue is now empty.");
    }
}

// /previous, /prev, /back: walk back to the previous track.
// The backend owns the play-history stack (vc.previous) and
// joins the call itself, so this works after /end too — no
// callActive gate here.
void Dispatcher::onPrevious(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    Json body = Json::objectOf({{"chat_id", Json(vcTarget(ctx))}});
    IpcResult r = vcCall(ctx, "previous", body);
    if (!r.ok) {
        if (r.error_message.find("no previous") != std::string::npos)
            reply(ctx, "No previous track in this chat.");
        else
            replyError(ctx, r);
        return;
    }
    setCallActive(vcTarget(ctx), true);
    const Json* np = r.data.find("now_playing");
    if (np && !ctx.silent_success) editNowPlayingCard(vcTarget(ctx), *np);
}

// /autoplay-skip, /askip (Phase 6): force an autoplay mix pick now.
// Contract vc.autoplay_skip (POST /v1/autoplay-skip). Same shape as
// onSkip: the backend answers {now_playing} with the picked track;
// a 400 "autoplay is off" or a 502 "no autoplay recommendation"
// surfaces honestly via replyError.
void Dispatcher::onAutoplaySkip(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    if (!callActive(vcTarget(ctx))) {
        reply(ctx, "Nothing is playing.");
        return;
    }
    Json body = Json::objectOf({{"chat_id", Json(vcTarget(ctx))}});
    IpcResult r = vcCall(ctx, "autoplay-skip", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* np = r.data.find("now_playing");
    const Json* track = np ? np->find("track") : nullptr;
    if (np && track && !track->isNull()) {
        editNowPlayingCard(vcTarget(ctx), *np);
    } else {
        setCallActive(vcTarget(ctx), false);
        reply(ctx, "Autoplay skipped — the queue is now empty.");
    }
}

void Dispatcher::onStop(const CommandContext& ctx) {
    static std::map<int64_t,int64_t> last_stop;
    int64_t now_s = (int64_t)std::time(nullptr);
    if (now_s - last_stop[vcTarget(ctx)] < 5) return;
    last_stop[vcTarget(ctx)] = now_s;
    if (!canManageVc(ctx)) return;
    settleAllQueueCards(vcTarget(ctx), "Queue cleared");
    bool was_active = callActive(vcTarget(ctx));
    Json body = Json::objectOf({{"chat_id", Json(vcTarget(ctx))}});
    IpcResult r = vcCall(ctx, "stop", body);
    setCallActive(vcTarget(ctx), false);
    // The backend owns the call: its stop ends the session. Reset the
    // per-chat playback flags the core keeps.
    setChatRtField(vcTarget(ctx), "loop", "0");
    setChatRtField(vcTarget(ctx), "speed", "1.0");
    setChatRtField(vcTarget(ctx), "bass", "0");
    setChatRtField(vcTarget(ctx), "muted", "0");
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    if (!ctx.silent_success) {
        // One "Playback stopped" reply; leave/queue-clear already
        // done above in background, and the message deletes itself
        // after 10s (user order 2026-12-12).
        std::string stop_user = userLabel(ctx);
        if (stop_user.empty() || stop_user == "0") {
            auto rn = store_.get("last_requester_name:" +
                                 std::to_string(vcTarget(ctx)));
            stop_user = rn && !rn->empty() ? *rn : "you";
        }
        int64_t id = was_active
            ? replyHtml(ctx, ui_texts::fmt(
                                 ui_texts::kStoppedCard,
                                 {{"user", ui_texts::htmlEscape(
                                               stop_user)}}))
            : -1;
        if (id > 0)
            scheduleDeleteAfter(ctx.message.chat.id, id, 10);
    }
}

// --- /volume shared step ----------------------------------------------------
// The panel Vol-/Vol+ buttons and the /volume text command share this
// step: the backend room owns the live volume, the core keeps only
// the last applied value (runtime hash) so the +/- buttons can step
// from it; the vc.volume call is the authority.
bool Dispatcher::applyVolume(const CommandContext& ctx, int64_t chat_id,
                             int target, std::string& toast_out) {
    int v = target;
    if (v < 0) v = 0;
    if (v > 200) v = 200;
    IpcResult r = vcCall(ctx, "volume",
                         Json::objectOf({
                             {"chat_id", Json(chat_id)},
                             {"volume", Json(static_cast<int64_t>(v))},
                         }));
    if (!r.ok) {
        toast_out = r.error_message;
        return false;
    }
    setChatRtField(chat_id, "volume", std::to_string(v));
    toast_out = ui_texts::toastVolumeSet(v);
    return true;
}

// --- /volume <0-200> (remix controls.ts, anonx-cpp handle_volume) ---------
// Text form of the /menu Vol-/Vol+ buttons: same vc.volume path, same
// 0-200 range, same "Volume set to N." reply. Usage, non-numeric and
// out-of-range inputs are refused honestly before any backend call;
// with nothing in the call the answer is "Not in call."
void Dispatcher::onVolume(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    std::string arg = trim(ctx.args);
    if (arg.empty()) {
        reply(ctx, ui_texts::kVolumeUsage);
        return;
    }
    // Strict integer: an optional '-' followed by digits only (stoi
    // would silently accept "80x" and "+80").
    std::string digits = arg;
    bool negative = false;
    if (!digits.empty() && digits[0] == '-') {
        negative = true;
        digits = digits.substr(1);
    }
    long value = 0;
    bool numeric = !digits.empty() && isDigits(digits);
    if (numeric) {
        try {
            value = std::stol(digits);
        } catch (...) {
            numeric = false;
        }
    }
    if (!numeric) {
        reply(ctx, ui_texts::kVolumeNotNumeric);
        return;
    }
    if (negative) value = -value;
    if (value < 0 || value > 200) {
        reply(ctx, ui_texts::kVolumeOutOfRange);
        return;
    }
    if (!callActive(vcTarget(ctx))) {
        reply(ctx, "Not in call.");
        return;
    }
    std::string toast;
    if (!applyVolume(ctx, vcTarget(ctx), static_cast<int>(value), toast)) {
        reply(ctx, toast);
        return;
    }
    reply(ctx, toast);
}

// --- /mix [song or URL] (TgMusicBot mix.go, §9-E3) ------------------------
// Posts mix.generate with the query, or with an empty query to seed
// from the current song. The backend returns a track list; the core
// enqueues it (vc.queue add per track) and renders the result
// through the existing queued card path (the first mix track's
// queued card, with the Play Now button). The fetching message is
// edited in place with the outcome, so the chat sees one message.
void Dispatcher::onMix(const CommandContext& ctx) {
    if (!isGroup(ctx)) { onSearch(ctx); return; }
    if (!playAllowed(ctx, false)) return;
    int64_t chat = vcTarget(ctx);
    std::string query = trim(ctx.args);
    // Bare /mix seeds from the current track (the backend rule);
    // with nothing playing there is no seed, so answer the usage
    // card instead of posting a mix the backend must refuse.
    if (query.empty() && !callActive(chat)) {
        replyHtml(ctx, ui_texts::kMixUsage);
        return;
    }
    std::string ack_err;
    int64_t fetching = tg_.sendPlainTextId(
        chat, ui_texts::nextPlayAckEmoji(chat), ctx.message.message_id,
        &ack_err);
    Json body = Json::objectOf({
        {"chat_id", Json(chat)},
        {"query", Json(query)},
        {"requested_by", Json(ctx.message.from.id)},
    });
    IpcResult r = vcCall(ctx, "mix.generate", body);
    // Edit the fetching message with the outcome; a failed edit
    // falls back to a fresh reply so the outcome is never lost.
    auto finish = [&](const std::string& text, const InlineKeyboard& kb) {
        std::string err;
        if (fetching > 0 &&
            tg_.editMessageText(chat, fetching, text, kb, &err))
            return;
        replyKb(ctx, text, kb);
    };
    if (!r.ok) {
        finish("Service error (" + r.error_code + "): " + r.error_message,
               InlineKeyboard{});
        return;
    }
    const Json* tracks = r.data.find("tracks");
    if (!tracks || tracks->size() == 0) {
        finish(ui_texts::kMixAlreadyQueued, InlineKeyboard{});
        return;
    }
    int added = 0;
    std::string add_error;
    for (const auto& t : tracks->asArray()) {
        Json add = Json::objectOf({
            {"chat_id", Json(chat)},
            {"action", Json("add")},
            {"track", t},
            {"requested_by", Json(ctx.message.from.id)},
        });
        IpcResult ar = vcCall(ctx, "queue", add);
        if (!ar.ok) {
            add_error = "Service error (" + ar.error_code + "): " +
                        ar.error_message;
            break;
        }
        ++added;
    }
    if (added == 0) {
        finish(add_error, InlineKeyboard{});
        return;
    }
    if (!add_error.empty()) {
        // Partial enqueue: say exactly how many landed before the
        // refusal, never a blanket success.
        finish("Added " + std::to_string(added) + " of " +
                   std::to_string(tracks->size()) +
                   " mix tracks, then failed: " + add_error,
               InlineKeyboard{});
        return;
    }
    // Queued card path: the first mix track's queued card. Its
    // display position comes from the queue list (the tail's
    // position, like finishPlay); when the list is unavailable the
    // honest fallback is a plain count, never a guessed position.
    const Json& first = tracks->asArray()[0];
    ui_texts::CardTrack ct = cardTrack(first, ctx.message.from.id);
    Json qbody = Json::objectOf({
        {"chat_id", Json(chat)},
        {"action", Json("list")},
    });
    IpcResult qr = vcCall(ctx, "queue", qbody);
    const Json* items = qr.ok ? qr.data.find("queue") : nullptr;
    if (items && items->size() > 0) {
        int pos = static_cast<int>(items->size()) - added + 1;
        finish(ui_texts::queuedText(pos, ct),
               ui_texts::queuedKeyboard(chat, ct.token));
    } else {
        finish("Added " + std::to_string(added) +
                   " mix tracks to the queue.",
               InlineKeyboard{});
    }
    deleteCommandMessage(ctx);
}

// --- /recognize (Music163bot-Go /recognize, §9-E4) ------------------------
// Replies to an audio or voice message: the core downloads it via
// the TDLib bot session (the same flow as vc.play_file) and posts
// audio.recognize with the local path. The reply names the
// identified track, or says honestly that nothing was recognized.
// When the backend has no provider token it answers
// engine_unavailable "Music recognition is not configured": that
// surfaces as the feature-unavailable reply, never a fabricated
// identification.
void Dispatcher::onRecognize(const CommandContext& ctx) {
    if (!ctx.message.has_reply_media ||
        (ctx.message.reply_media_kind != "audio" &&
         ctx.message.reply_media_kind != "voice")) {
        reply(ctx, ui_texts::kRecognizeUsage);
        return;
    }
    std::string saved, err;
    if (!tg_.downloadFile(ctx.message.reply_media_file_id,
                          cfg_.data_dir + "/recognize", saved, err)) {
        reply(ctx, "Could not fetch the replied file: " + err);
        return;
    }
    Json body = Json::objectOf({
        {"file_path", Json(saved)},
        {"file_id", Json(ctx.message.reply_media_file_id)},
    });
    IpcResult r = vcCall(ctx, "audio.recognize", body);
    if (!r.ok) {
        if (r.error_code == "engine_unavailable" &&
            r.error_message.find("not configured") != std::string::npos) {
            reply(ctx, ui_texts::kRecognizeNotConfigured);
            return;
        }
        replyError(ctx, r);
        return;
    }
    const Json* rec = r.data.find("recognized");
    if (!rec || !rec->asBool()) {
        reply(ctx, ui_texts::kRecognizeNotFound);
        return;
    }
    std::string name =
        r.data.find("name") ? r.data.find("name")->asString() : "";
    std::string artists =
        r.data.find("artists") ? r.data.find("artists")->asString() : "";
    std::string album =
        r.data.find("album") ? r.data.find("album")->asString() : "";
    if (name.empty()) {
        const Json* track = r.data.find("track");
        if (track) {
            name = track->find("title") ? track->find("title")->asString()
                                        : "";
            artists = track->find("artist")
                          ? track->find("artist")->asString()
                          : "";
        }
    }
    replyHtml(ctx, ui_texts::recognizeText(name, artists, album));
}

void Dispatcher::onQueue(const CommandContext& ctx) {
    if (trim(ctx.args) == "help") {
        replyHtml(ctx, ui_texts::kQueueHelpOps);
        return;
    }
    renderQueueCard(ctx, false);
}

void Dispatcher::onLoop(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    if (!callActive(vcTarget(ctx))) {
        replyHtml(ctx, ui_texts::kCtlNotStreaming);
        return;
    }
    auto args = splitArgs(ctx.args);
    int64_t chat = vcTarget(ctx);
    if (args.empty()) {
        int n = chatRtIntField(chat, "loop", 0);
        bool lq = chatRtIntField(chat, "loop_queue", 0) != 0;
        replyHtml(ctx, lq ? ui_texts::kCtlLoopQueueOn
                    : n > 0 ? ui_texts::kCtlLoopOn
                            : "Usage: /loop <1-10|queue|off>");
        return;
    }
    std::string a = lowerStr(args[0]);
    if (a == "queue") {
        // Loop-queue mode (openradiobot /loop queue, audit
        // 2026-12-13 item 25): ended track re-queues at the end.
        Json body = Json::objectOf({
            {"chat_id", Json(chat)},
            {"loop_queue", Json(true)},
        });
        IpcResult r = vcCall(ctx, "loop", body);
        if (!r.ok) {
            replyError(ctx, r);
            return;
        }
        setChatRtField(chat, "loop_queue", "1");
        replyHtml(ctx, ui_texts::kCtlLoopQueueOn);
        return;
    }
    int64_t count = -1;
    if (a == "off" || a == "disable") {
        count = 0;
    } else if (isDigits(a)) {
        long n = std::stol(a.substr(0, 9));
        if (n < 1) n = 0;
        if (n > 10) n = 10;
        count = n;
    } else {
        reply(ctx, "Usage: /loop <1-10|queue|off>");
        return;
    }
    // Native vc.loop (§1.8, §10-D3): the backend replays the current
    // track `count` times at the natural track end (0 = off). The old
    // copy-queueing path is deleted — queueing N copies AND setting
    // the loop count would loop the track 2N times.
    Json body = Json::objectOf({
        {"chat_id", Json(chat)},
        {"count", Json(count)},
    });
    IpcResult r = vcCall(ctx, "loop", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    setChatRtField(chat, "loop", std::to_string(count));
    if (count == 0) setChatRtField(chat, "loop_queue", "0");
    replyHtml(ctx, count > 0 ? ui_texts::kCtlLoopOn
                             : ui_texts::kCtlLoopOff);
}

void Dispatcher::onSeek(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    auto args = splitArgs(ctx.args);
    if (args.empty() || !isDigits(args[0])) {
        reply(ctx, std::string("Usage: /") + ctx.command + " <seconds>");
        return;
    }
    int to_seek = std::stoi(args[0]);
    if (to_seek < 10) {
        reply(ctx, "Seek at least 10 seconds.");
        return;
    }
    Json np, track;
    if (!nowPlaying(vcTarget(ctx), np, track)) {
        reply(ctx, "Nothing is playing.");
        return;
    }
    const Json* paused = np.find("paused");
    if (paused && paused->asBool()) {
        reply(ctx, "Playback is paused.");
        return;
    }
    int64_t dur =
        track.find("duration_sec") ? track.find("duration_sec")->asInt() : 0;
    if (!dur) {
        reply(ctx, "This track has no known duration, cannot seek.");
        return;
    }
    int64_t pos =
        np.find("position_sec") ? np.find("position_sec")->asInt() : 0;
    int64_t target = 0;
    if (ctx.command == "seekback") {
        target = pos - to_seek;
        if (target < 1) target = 1;
    } else {
        target = pos + to_seek;
        if (target + 10 > dur) target = dur - 5;
    }
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"position_sec", Json(target)},
    });
    IpcResult r = vcCall(ctx, "seek", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    std::string text = std::string("Seeked ") +
                       (ctx.command == "seekback" ? "backward" : "forward") +
                       " to " + fmtSeconds(target) + ".";
    // The backend owns the call and the audio: its seek is the seek.
    // No core-side re-attach step remains.
    reply(ctx, text);
}

void Dispatcher::onClear(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    if (!callActive(vcTarget(ctx))) {
        replyHtml(ctx, ui_texts::kCtlNotStreaming);
        return;
    }
    Json list_body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"action", Json("list")},
    });
    IpcResult q = vcCall(ctx, "queue", list_body);
    if (q.ok) {
        const Json* items = q.data.find("queue");
        // Waiting-only list (§1.7): every item is a queued track,
        // so a non-empty list is worth saving for /restore.
        if (items && items->size() > 0)
            store_.set("cleared:" + std::to_string(vcTarget(ctx)),
                       items->dump());
    }
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"action", Json("clear")},
    });
    IpcResult r = vcCall(ctx, "queue", body);
    if (r.ok) settleAllQueueCards(vcTarget(ctx), "Queue cleared");
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    int cleared = 0;
    {
        // The snapshot saved above (before the clear) is the waiting
        // queue: every item in it was cleared (the current track
        // keeps playing — it was never in the list, §1.7).
        auto snap = store_.get("cleared:" + std::to_string(vcTarget(ctx)));
        if (snap) {
            try {
                Json arr = Json::parse(*snap);
                cleared = static_cast<int>(arr.size());
            } catch (...) {
            }
        }
    }
    if (cleared == 0) {
        replyHtml(ctx, ui_texts::kQueueAlreadyEmpty);
        return;
    }
    replyHtml(ctx, ui_texts::queueClearedText(cleared, userLabel(ctx)));
}

void Dispatcher::onRestore(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    auto saved = store_.get("cleared:" + std::to_string(vcTarget(ctx)));
    if (!saved || saved->empty()) {
        replyHtml(ctx, ui_texts::kQueueRestoreNone);
        return;
    }
    Json arr;
    try {
        arr = Json::parse(*saved);
    } catch (...) {
        replyHtml(ctx, ui_texts::kQueueRestoreNone);
        return;
    }
    int added = 0;
    // The saved queue is the waiting queue (§1.7): restore every
    // item — nothing is skipped, the current track was never in it.
    for (size_t i = 0; i < arr.asArray().size(); ++i) {
        const Json& item = arr.asArray()[i];
        const Json* track = item.find("track");
        if (!track) continue;
        Json body = Json::objectOf({
            {"chat_id", Json(vcTarget(ctx))},
            {"action", Json("add")},
            {"track", *track},
            {"requested_by", Json(ctx.message.from.id)},
        });
        IpcResult r = vcCall(ctx, "queue", body);
        if (!r.ok) {
            // Duplicate admission: a track already playing/queued
            // is skipped, the rest still restores.
            if (r.error_message.find("already in the queue") !=
                std::string::npos)
                continue;
            break;
        }
        ++added;
    }
    if (added) {
        store_.del("cleared:" + std::to_string(vcTarget(ctx)));
        replyHtml(ctx, ui_texts::queueRestoredText(userLabel(ctx)));
    } else {
        reply(ctx, "Could not restore the queue (engine error).");
    }
}

void Dispatcher::onRemove(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        replyHtml(ctx, ui_texts::kRemoveUsage);
        return;
    }
    // Positions are the 1-based up-next numbers from /queue. The
    // backend queue is waiting-only and 0-based (§1.7, §10-D4), so
    // display position N is backend position N−1 — the current track
    // is never in the list and can never be removed this way.
    // Syntax (§5, NoxBeats usage line): a single position, a range
    // "1-5", or a list "1,3,5". Ranges/lists remove from the highest
    // position down, so earlier positions stay valid.
    std::vector<int64_t> positions;
    std::string spec = args[0];
    auto parse_num = [](const std::string& t, int64_t& out) {
        if (t.empty()) return false;
        for (char c : t)
            if (c < '0' || c > '9') return false;
        try {
            out = std::stoll(t);
        } catch (...) {
            return false;
        }
        return out >= 1;
    };
    if (spec.find('-') != std::string::npos) {
        size_t dash = spec.find('-');
        int64_t lo = 0, hi = 0;
        if (!parse_num(spec.substr(0, dash), lo) ||
            !parse_num(spec.substr(dash + 1), hi) || hi < lo) {
            replyHtml(ctx, ui_texts::kRemoveUsage);
            return;
        }
        for (int64_t p = hi; p >= lo; --p) positions.push_back(p);
    } else if (spec.find(',') != std::string::npos) {
        std::string cur;
        for (char c : spec + ",") {
            if (c == ',') {
                int64_t p = 0;
                if (!parse_num(cur, p)) {
                    replyHtml(ctx, ui_texts::kRemoveUsage);
                    return;
                }
                positions.push_back(p);
                cur.clear();
            } else {
                cur += c;
            }
        }
        std::sort(positions.begin(), positions.end(),
                  std::greater<int64_t>());
        positions.erase(std::unique(positions.begin(), positions.end()),
                        positions.end());
    } else {
        int64_t p = 0;
        if (!parse_num(spec, p)) {
            replyHtml(ctx, ui_texts::kRemoveUsage);
            return;
        }
        positions.push_back(p);
    }
    // The title for the single-remove reply comes from the queue list.
    Json list_body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"action", Json("list")},
    });
    IpcResult q = vcCall(ctx, "queue", list_body);
    if (!q.ok) {
        replyError(ctx, q);
        return;
    }
    const Json* items = q.data.find("queue");
    if (!items) {
        replyHtml(ctx, ui_texts::kRemoveBadPos);
        return;
    }
    std::string first_title;
    for (int64_t p : positions) {
        if (p < 1 || p > static_cast<int64_t>(items->size())) {
            replyHtml(ctx, ui_texts::kRemoveBadPos);
            return;
        }
        if (positions.size() == 1) {
            const Json* t =
                items->asArray()[static_cast<size_t>(p) - 1].find("track");
            if (t && t->find("title"))
                first_title = t->find("title")->asString();
        }
    }
    int removed = 0;
    for (int64_t p : positions) {
        Json body = Json::objectOf({
            {"chat_id", Json(vcTarget(ctx))},
            {"action", Json("remove")},
            // Display N -> backend waiting position N−1 (§10-D4).
            {"position", Json(p - 1)},
        });
        IpcResult r = vcCall(ctx, "queue", body);
        if (!r.ok) {
            replyError(ctx, r);
            return;
        }
        ++removed;
    }
    if (removed == 1)
        replyHtml(ctx, ui_texts::queueRemovedText(
                           static_cast<int>(positions[0]),
                           ui_texts::htmlEscape(first_title), userLabel(ctx)));
    else
        replyHtml(ctx, ui_texts::queueRemovedManyText(removed,
                                                      userLabel(ctx)));
}

void Dispatcher::onMove(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    auto args = splitArgs(ctx.args);
    if (args.size() < 2 || !isDigits(args[0]) || !isDigits(args[1])) {
        replyHtml(ctx, ui_texts::kMoveUsage);
        return;
    }
    int64_t from = std::stoll(args[0]);
    int64_t to = std::stoll(args[1]);
    if (from < 1 || to < 1) {
        replyHtml(ctx, ui_texts::kRemoveBadPos);
        return;
    }
    if (from == to) {
        reply(ctx, "Already at position " + std::to_string(to) + ".");
        return;
    }
    // One atomic backend move (vc.queue action=move, 0-based
    // waiting positions). The old list -> remove-all -> re-add
    // rebuild lost requesters and broke under duplicate
    // admission.
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"action", Json("move")},
        {"from", Json(from - 1)},
        {"to", Json(to - 1)},
    });
    IpcResult r = vcCall(ctx, "queue", body);
    if (!r.ok) {
        if (r.error_message.find("out of range") != std::string::npos)
            replyHtml(ctx, ui_texts::kRemoveBadPos);
        else
            replyError(ctx, r);
        return;
    }
    replyHtml(ctx, ui_texts::queueMovedText(static_cast<int>(from),
                                              static_cast<int>(to),
                                              userLabel(ctx)));
}

void Dispatcher::onShuffle(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    if (!callActive(vcTarget(ctx))) {
        replyHtml(ctx, ui_texts::kCtlNotStreaming);
        return;
    }
    // One atomic backend shuffle of the waiting queue
    // (vc.queue action=shuffle); the rebuild it replaces lost
    // requesters and broke under duplicate admission.
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"action", Json("shuffle")},
    });
    IpcResult r = vcCall(ctx, "queue", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* items = r.data.find("queue");
    if (!items || items->size() < 2) {
        replyHtml(ctx, ui_texts::kShuffleFew);
        return;
    }
    replyHtml(ctx, ui_texts::queueShuffledText(
                        static_cast<int>(items->size()), userLabel(ctx)));
}

void Dispatcher::onPos(const CommandContext& ctx) {
    Json np, track;
    if (!nowPlaying(vcTarget(ctx), np, track)) {
        replyHtml(ctx, ui_texts::kCtlNotStreaming);
        return;
    }
    int64_t pos =
        np.find("position_sec") ? np.find("position_sec")->asInt() : 0;
    int64_t dur =
        track.find("duration_sec") ? track.find("duration_sec")->asInt() : 0;
    std::string speed = chatRtField(vcTarget(ctx), "speed", "1.0");
    replyHtml(ctx, ui_texts::fmt(ui_texts::kPositionText,
                                 {{"title",
                                   ui_texts::htmlEscape(
                                       track.find("title")
                                           ? track.find("title")->asString()
                                           : "?")},
                                  {"position", fmtSeconds(pos)},
                                  {"duration", dur ? fmtSeconds(dur) : "∞"},
                                  {"speed", speed}}));
}

void Dispatcher::onJump(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    auto args = splitArgs(ctx.args);
    int to = args.empty() ? -1 : parseTime(args[0]);
    if (to < 0) {
        reply(ctx, "Usage: /jump <mm:ss>");
        return;
    }
    Json np, track;
    if (!nowPlaying(vcTarget(ctx), np, track)) {
        reply(ctx, "Nothing is playing.");
        return;
    }
    const Json* paused = np.find("paused");
    if (paused && paused->asBool()) {
        reply(ctx, "Playback is paused.");
        return;
    }
    int64_t dur =
        track.find("duration_sec") ? track.find("duration_sec")->asInt() : 0;
    if (!dur) {
        reply(ctx, "This track has no known duration, cannot jump.");
        return;
    }
    if (to + 5 > dur) {
        reply(ctx, "That is past the end of the track (" + fmtSeconds(dur) +
                       ").");
        return;
    }
    if (to < 1) to = 1;
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"position_sec", Json(static_cast<int64_t>(to))},
    });
    IpcResult r = vcCall(ctx, "seek", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    std::string text = "Jumped to " + fmtSeconds(to) + ".";
    // The backend owns the call and the audio: its seek is the seek.
    reply(ctx, text);
}

void Dispatcher::onSpeed(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        reply(ctx, "Current speed: " + chatRtField(chat, "speed", "1.0") +
                       "x. Usage: /speed <0.5-4.0|normal>");
        return;
    }
    if (!canManageVc(ctx)) return;
    std::string a = lowerStr(args[0]);
    double sp = 0;
    if (a == "normal" || a == "reset" || a == "off") {
        sp = 1.0;
    } else {
        if (!a.empty() && a.back() == 'x') a.pop_back();
        char* end = nullptr;
        sp = std::strtod(a.c_str(), &end);
        if (a.empty() || end == a.c_str() || *end != '\0' ||
            !std::isfinite(sp))
            sp = 0;
    }
    if (sp < 0.5 || sp > 4.0) {
        reply(ctx, "Speed must be 0.5x to 4.0x.");
        return;
    }
    // Applied speed (port group A item 1 — NoxBeats atempo /
    // Parvati restart-at-position): vc.speed stores the value on
    // the room AND pushes it to the running DSP stream as a
    // zero-restart parameter change. live_applied in the response
    // is the backend's confirmation; the reply never claims the
    // speed changed when it was only recorded for the next track.
    Json body = Json::objectOf({
        {"chat_id", Json(chat)},
        {"speed", Json(sp)},
    });
    IpcResult r = vcCall(ctx, "speed", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    setChatRtField(chat, "speed", std::to_string(sp));
    char b[16];
    std::snprintf(b, sizeof b, "%.2g", sp);
    bool live = false;
    if (const Json* la = r.data.find("live_applied")) live = la->asBool();
    if (live) {
        reply(ctx, std::string("Speed set to ") + b + "x.");
    } else {
        reply(ctx, std::string("Speed ") + b +
                       "x saved — it applies from the next track "
                       "(nothing is playing right now).");
    }
}

void Dispatcher::onBass(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        reply(ctx, "Current bass: " + std::to_string(chatRtIntField(chat, "bass", 0)) +
                       ". Usage: /bass <0-100|on|off|max>");
        return;
    }
    if (!canManageVc(ctx)) return;
    std::string a = lowerStr(args[0]);
    int lvl = -1;
    if (a == "off" || a == "reset" || a == "normal") lvl = 0;
    else if (a == "on") lvl = 50;
    else if (a == "max") lvl = 100;
    else if (isDigits(a) && a.size() <= 3) lvl = std::stoi(a);
    if (lvl < 0 || lvl > 100) {
        reply(ctx, "Bass must be 0-100.");
        return;
    }
    // Applied bass (port group A item 1 — NoxBeats bass/equalizer/
    // alimiter chain): vc.bass stores the level on the room AND
    // pushes it to the running DSP stream live. Same honest
    // live_applied reporting as /speed.
    Json body = Json::objectOf({
        {"chat_id", Json(chat)},
        {"bass", Json(static_cast<int64_t>(lvl))},
    });
    IpcResult r = vcCall(ctx, "bass", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    setChatRtField(chat, "bass", std::to_string(lvl));
    bool live = false;
    if (const Json* la = r.data.find("live_applied")) live = la->asBool();
    if (live) {
        reply(ctx, "Bass set to " + std::to_string(lvl) + ".");
    } else {
        reply(ctx, "Bass " + std::to_string(lvl) +
                       " saved — it applies from the next track "
                       "(nothing is playing right now).");
    }
}

void Dispatcher::onMute(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    bool mute = ctx.command == "mute";
    int64_t chat = vcTarget(ctx);
    int cur = chatRtIntField(chat, "muted", 0);
    if ((cur != 0) == mute) {
        replyHtml(ctx, mute ? ui_texts::kCtlAlreadyMuted
                            : ui_texts::kCtlNotMuted);
        return;
    }
    // The backend work lives in muteVoice (shared with POST /v1/mute).
    // Its "Nothing is playing." error is the reply verbatim, matching
    // the old wording; any other failure is "Could not mute: <reason>".
    std::string err;
    if (!muteVoice(chat, mute, err)) {
        if (err == "Nothing is playing.") {
            reply(ctx, err);
        } else {
            reply(ctx, std::string("Could not ") +
                           (mute ? "mute: " : "unmute: ") + err);
        }
        return;
    }
    replyHtml(ctx, mute ? ui_texts::kCtlMuted : ui_texts::kCtlUnmuted);
    // TODO1-D timed mute: /mute 30s auto-unmutes.
    if (mute) {
        int secs = parseDurationSec(trim(ctx.args));
        if (secs > 0) {
            scheduleRevert(chat, "mute", secs);
            reply(ctx, "Auto-unmute in " + trim(ctx.args) + ".");
        }
    } else {
        reverts_.erase(chat);
    }
}

void Dispatcher::onJoin(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    int64_t chat = vcTarget(ctx);
    if (callActive(chat)) {
        replyHtml(ctx, ui_texts::kCtlAlreadyJoined);
        return;
    }
    // The backend owns the call: vc.join asks it to join, and the
    // backend drives the duplex JoinRequest handshake (the core runs
    // TDLib joinVideoChat on the shared assistant session there).
    std::string err;
    if (!joinVoice(chat, err)) {
        reply(ctx, "Could not join the voice chat: " + err);
        return;
    }
    replyHtml(ctx, ui_texts::kCtlJoined);
}

void Dispatcher::onReplay(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    Json np, track;
    if (!nowPlaying(vcTarget(ctx), np, track)) {
        replyHtml(ctx, ui_texts::kCtlNotStreaming);
        return;
    }
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"position_sec", Json(static_cast<int64_t>(1))},
    });
    IpcResult r = vcCall(ctx, "seek", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    std::string text = ui_texts::kToastReplayOk;
    // The backend owns the call and the audio: its seek is the seek.
    reply(ctx, text);
}

void Dispatcher::onPlayer(const CommandContext& ctx) {
    Json np, track;
    if (!nowPlaying(vcTarget(ctx), np, track)) {
        replyHtml(ctx, ui_texts::kCtlNotStreaming);
        return;
    }
    // /player re-sends the current card and deletes the old one (§4).
    int64_t old_id = 0;
    bool was_photo = false;
    if (cardInfo(vcTarget(ctx), old_id, was_photo) && old_id != 0)
        tg_.deleteMessage(vcTarget(ctx), old_id);
    sendNowPlayingCard(vcTarget(ctx), np, "Now playing");
}

void Dispatcher::onLyrics(const CommandContext& ctx) {
    std::string query = trim(ctx.args);
    bool named = !query.empty();
    std::string card_title;
    if (!named) {
        // Current track (remix §2.6): no args -> the playing song.
        Json np, track;
        if (!nowPlaying(vcTarget(ctx), np, track)) {
            replyHtml(ctx, ui_texts::kLyricsNotStreaming);
            return;
        }
        query = track.find("title") ? track.find("title")->asString() : "";
        card_title = query;
        if (query.empty()) {
            replyHtml(ctx, ui_texts::kLyricsNotFound);
            return;
        }
    }
    // NetEase search -> lyrics (netease.lyrics needs a track id).
    Json sbody = Json::objectOf({
        {"query", Json(query)},
        {"limit", Json(static_cast<int64_t>(1))},
    });
    IpcResult s = ipc_.post("netease/search", sbody, 20);
    if (!s.ok) {
        replyError(ctx, s);
        return;
    }
    const Json* results = s.data.find("results");
    if (!results || results->size() == 0) {
        replyHtml(ctx, named ? ui_texts::kLyricsNoResults
                             : ui_texts::kLyricsNotFound);
        return;
    }
    const Json* first = &results->asArray()[0];
    std::string tid = first->find("id") ? first->find("id")->asString() : "";
    if (tid.empty()) {
        replyHtml(ctx, named ? ui_texts::kLyricsNoResults
                             : ui_texts::kLyricsNotFound);
        return;
    }
    Json lbody = Json::objectOf({{"track_id", Json(tid)}});
    IpcResult l = ipc_.post("netease/lyrics", lbody, 20);
    if (!l.ok) {
        replyHtml(ctx, ui_texts::kLyricsFail);
        return;
    }
    const Json* lyrics = l.data.find("lyrics");
    std::string text = lyrics ? lyrics->asString() : "";
    if (text.empty()) {
        replyHtml(ctx, named ? ui_texts::kLyricsNoResults
                             : ui_texts::kLyricsNotFound);
        return;
    }
    if (named) {
        // Named song (Music163bot §6.5): the .lrc as a document with
        // the lyric as an expandable quote caption (timestamps
        // stripped, truncated to 1024 characters + "…" when longer).
        std::string title =
            first->find("title") ? first->find("title")->asString() : query;
        std::string stripped;
        {
            std::istringstream in(text);
            std::string line;
            while (std::getline(in, line)) {
                // Drop [mm:ss.xx] timestamp prefixes.
                while (line.size() > 1 && line[0] == '[') {
                    size_t close = line.find(']');
                    if (close == std::string::npos) break;
                    line = line.substr(close + 1);
                }
                if (!line.empty() && line[0] == ' ') line.erase(0, 1);
                stripped += line + "\n";
            }
        }
        std::string safe;
        for (char c : title) {
            if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
                (c >= '0' && c <= '9') || c == '-' || c == '_' || c == ' ')
                safe += c;
        }
        if (safe.empty()) safe = "lyrics";
        // The service writes the raw .lrc itself and returns its path
        // (IPC-5 lrc_path, ruling 4): send that file when present — a
        // real .lrc keeps its timestamps. Otherwise fall back to
        // writing our own stripped copy under <data_dir>/lyrics. The
        // caption is the stripped lyric either way (§6: timestamps
        // stripped in the caption, not the file).
        std::string path;
        const Json* lrc = l.data.find("lrc_path");
        if (lrc && !lrc->asString().empty()) {
            path = lrc->asString();
        } else {
            std::string dir = cfg_.data_dir + "/lyrics";
            std::error_code ec;
            std::filesystem::create_directories(dir, ec);
            path = dir + "/" + safe + ".lrc";
            std::ofstream out(path, std::ios::binary);
            if (!out) {
                replyHtml(ctx, ui_texts::kLyricsFail);
                return;
            }
            out << stripped;
        }
        std::string cap_lyric =
            ui_texts::truncUtf8(ui_texts::htmlEscape(stripped), 1024);
        std::string caption = "<blockquote expandable>" + cap_lyric +
                              "</blockquote>";
        std::string err;
        if (tg_.sendFile(ctx.message.chat.id, path, caption, &err) < 0)
            replyError(ctx, IpcResult{false, Json(), "send_failed", err});
        return;
    }
    // Current track (remix): the card, chunked at 4096 characters.
    std::string header = ui_texts::fmt(
        ui_texts::kLyricsCard,
        {{"title", ui_texts::htmlEscape(card_title)}, {"lyrics", ""}});
    size_t first_room = 4096 > header.size() ? 4096 - header.size() : 0;
    std::string first_chunk = ui_texts::truncUtf8(
        ui_texts::htmlEscape(text), static_cast<int>(first_room));
    replyRich(ctx, rich_ui::lyricsCard(
                       card_title, rich::htmlUnescape(first_chunk),
                       ui_texts::fmt(ui_texts::kLyricsCard,
                                     {{"title",
                                       ui_texts::htmlEscape(card_title)},
                                      {"lyrics", first_chunk}})));
    // Remaining chunks (plain text, 4096 chars each). The first chunk
    // is a prefix of the escaped text, so its byte size is the exact
    // offset to resume from.
    std::string escaped = ui_texts::htmlEscape(text);
    size_t done = first_chunk.size();
    while (done < escaped.size()) {
        std::string chunk = ui_texts::truncUtf8(
            escaped.substr(done), 4096);
        if (chunk.empty()) break;
        replyHtml(ctx, chunk);
        done += chunk.size();
    }
}

// --- handlers: search / download / radio / share / engine -------------------
// A download failure means "the track is not available yet" when the
// backend says so in these words (lemonic TRACK_NOT_AVAILABLE):
// the card then offers a Check Again retry instead of a dead end.
static bool isNotAvailableYet(const std::string& error) {
    std::string low;
    low.reserve(error.size());
    for (char c : error)
        low += static_cast<char>(std::tolower(
            static_cast<unsigned char>(c)));
    return low.find("not available") != std::string::npos ||
           low.find("not yet available") != std::string::npos ||
           low.find("still being processed") != std::string::npos;
}
std::string Dispatcher::searchResultsText(const std::string& query,
                                          const Json& results, int page) {
    std::string text = ui_texts::searchHeaderText(query);
    size_t start = static_cast<size_t>((page - 1) * 10);
    size_t end = std::min(results.size(), start + 10);
    for (size_t i = start; i < end; ++i) {
        const Json& t = results.asArray()[i];
        auto str_field = [&t](const char* key) {
            const Json* f = t.find(key);
            return f ? f->asString() : std::string();
        };
        std::string dur = str_field("duration_str");
        if (dur.empty()) {
            const Json* ds = t.find("duration_sec");
            if (ds && ds->asInt() > 0) dur = ui_texts::mmss(ds->asInt());
        }
        std::string views;
        if (const Json* v = t.find("views"))
            views = std::to_string(v->asInt());
        bool is_live = false;
        if (const Json* l = t.find("is_live")) is_live = l->asBool();
        std::string artists = str_field("artist");
        if (artists.empty()) artists = str_field("uploader");
        text += "\n" + ui_texts::searchResultLine(
                          static_cast<int>(i + 1),
                          ui_texts::htmlEscape(str_field("title")),
                          str_field("url"),
                          ui_texts::htmlEscape(artists), dur, views,
                          str_field("upload_time"),
                          ui_texts::htmlEscape(str_field("uploader")),
                          is_live);
    }
    text += "\n";
    text += ui_texts::kSearchFooter;
    int total_pages = static_cast<int>((results.size() + 9) / 10);
    std::string footer = ui_texts::searchPageFooterText(page, total_pages);
    if (!footer.empty()) text += "\n" + footer;
    return text;
}

std::vector<rich_ui::SearchRow> Dispatcher::searchResultRows(
    const Json& results, int page) {
    std::vector<rich_ui::SearchRow> rows;
    size_t start = static_cast<size_t>((page - 1) * 10);
    size_t end = std::min(results.size(), start + 10);
    for (size_t i = start; i < end; ++i) {
        const Json& t = results.asArray()[i];
        auto str_field = [&t](const char* key) {
            const Json* f = t.find(key);
            return f ? f->asString() : std::string();
        };
        rich_ui::SearchRow r;
        r.n = static_cast<int>(i + 1);
        r.title = str_field("title");
        r.url = str_field("url");
        r.artists = str_field("artist");
        if (r.artists.empty()) r.artists = str_field("uploader");
        r.duration = str_field("duration_str");
        if (r.duration.empty()) {
            const Json* ds = t.find("duration_sec");
            if (ds && ds->asInt() > 0) r.duration = ui_texts::mmss(ds->asInt());
        }
        if (const Json* l = t.find("is_live")) r.is_live = l->asBool();
        rows.push_back(std::move(r));
    }
    return rows;
}

InlineKeyboard Dispatcher::searchResultsKeyboard(int64_t user_id,
                                                 const std::string& query,
                                                 const Json& results,
                                                 int page) {
    size_t start = static_cast<size_t>((page - 1) * 10);
    size_t end = std::min(results.size(), start + 10);
    std::vector<std::pair<int, std::string>> picks;
    for (size_t i = start; i < end; ++i) {
        const Json& t = results.asArray()[i];
        std::string id = t.find("id") ? t.find("id")->asString() : "";
        picks.emplace_back(static_cast<int>(i + 1),
                           ui_texts::cbSearchPick(static_cast<int>(i + 1),
                                                  user_id,
                                                  ui_texts::trackToken(id)));
    }
    InlineKeyboard kb = ui_texts::searchKeyboard(picks);
    int total_pages = static_cast<int>((results.size() + 9) / 10);
    if (total_pages > 1) {
        InlineKeyboard nav = ui_texts::searchPageKeyboard(
            user_id, page, ui_texts::queryHash(query), page > 1,
            end < results.size(), total_pages);
        for (auto& row : nav) kb.push_back(std::move(row));
    }
    return kb;
}

void Dispatcher::onSearch(const CommandContext& ctx) {
    std::string query = trim(ctx.args);
    if (query.empty()) {
        replyHtml(ctx, ui_texts::kSearchNoQuery);
        return;
    }
    // Query cap (§7): 50 chars for the command form.
    if (query.size() > 50) query = query.substr(0, 50);
    // Per-user cooldown (lemonic "Too frequent"): 5 s between searches.
    auto cool = store_.get("searchcool:" + std::to_string(ctx.message.from.id));
    long long now_s =
        std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now().time_since_epoch())
            .count();
    if (cool) {
        try {
            long long last = std::stoll(*cool);
            if (now_s - last < 5) {
                replyHtml(ctx, ui_texts::searchTooFrequentText(
                                   static_cast<int>(5 - (now_s - last))));
                return;
            }
        } catch (...) {
        }
    }
    store_.set("searchcool:" + std::to_string(ctx.message.from.id),
               std::to_string(now_s));
    // Typed search (lemonic createSearchResults): /search album|
    // playlist|artist <query> lists Deezer collections; tapping one
    // opens its tracklist card (pl:search:col:...).
    {
        std::string first = lowerStr(query.substr(0, query.find(' ')));
        if ((first == "album" || first == "playlist" ||
             first == "artist") &&
            query.size() > first.size()) {
            std::string rest = trim(query.substr(first.size()));
            if (!rest.empty()) {
                Json tbody = Json::objectOf({
                    {"query", Json(rest)},
                    {"type", Json(first)},
                    {"limit", Json(static_cast<int64_t>(10))},
                });
                IpcResult tr = ipc_.post("search", tbody, 20);
                if (!tr.ok) {
                    replyError(ctx, tr);
                    return;
                }
                const Json* cols = tr.data.find("collections");
                if (!cols || cols->size() == 0) {
                    replyHtml(ctx, ui_texts::kSearchNoResults);
                    return;
                }
                std::string text = "<b>" + first + " results for " +
                                   ui_texts::htmlEscape(rest) +
                                   "</b> (Deezer)\n";
                InlineKeyboard kb;
                int i = 0;
                for (const auto& c : cols->asArray()) {
                    ++i;
                    std::string title = c.find("title")
                                            ? c.find("title")->asString()
                                            : "";
                    std::string artist = c.find("artist")
                                             ? c.find("artist")->asString()
                                             : "";
                    std::string cid =
                        c.find("id") ? c.find("id")->asString() : "";
                    text += std::to_string(i) + ". <b>" +
                            ui_texts::htmlEscape(title) + "</b>";
                    if (!artist.empty())
                        text += " — " + ui_texts::htmlEscape(artist);
                    if (const Json* tc = c.find("track_count");
                        tc && tc->asInt() > 0)
                        text += " (" + std::to_string(tc->asInt()) +
                                " tracks)";
                    text += "\n";
                    std::string label = std::to_string(i) + ". " + title;
                    if (label.size() > 48) label = label.substr(0, 48);
                    kb.push_back({InlineButton::callback(
                        label,
                        "pl:search:col:" + first + ":" + cid + ":" +
                            std::to_string(ctx.message.from.id))});
                }
                replyKb(ctx, text, kb);
                return;
            }
        }
    }
    // Optional source prefix: ne: -> NetEase, else vc-ts (all sources).
    bool netease = query.rfind("ne:", 0) == 0 ||
                   query.rfind("netease:", 0) == 0;
    std::string q = netease ? trim(query.substr(query.find(':') + 1))
                            : query;
    if (q.empty()) {
        replyHtml(ctx, ui_texts::kSearchNoQuery);
        return;
    }
    Json body;
    IpcResult r;
    if (netease) {
        body = Json::objectOf({
            {"query", Json(q)},
            {"limit", Json(static_cast<int64_t>(10))},
        });
        r = ipc_.post("netease/search", body, 20);
    } else {
        body = Json::objectOf({
            {"query", Json(q)},
            {"source", Json("all")},
            {"limit", Json(static_cast<int64_t>(10))},
        });
        r = ipc_.post("search", body, 20);
    }
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* results = r.data.find("results");
    if (!results || results->size() == 0) {
        replyHtml(ctx, ui_texts::kSearchNoResults);
        return;
    }
    int total_pages = static_cast<int>((results->size() + 9) / 10);
    int64_t msg = replyRich(
        ctx, rich_ui::searchCard(
                 q, searchResultRows(*results, 1), 1, total_pages,
                 searchResultsKeyboard(ctx.message.from.id, q, *results, 1),
                 searchResultsText(q, *results, 1)));
    if (msg > 0)
        storeSearchSession(ctx.message.from.id, q, *results, msg);
}


// --- /genre + typed collections (port group C, items 19/24) --------
// beetube genre/latest browse + lemonic typed album/playlist search,
// over the backend's Deezer-backed search.query typed modes.

void Dispatcher::onGenre(const CommandContext& ctx) {
    std::string arg = trim(ctx.args);
    IpcResult r = ipc_.post(
        "search",
        Json::objectOf({{"type", Json("genres")},
                        {"query", Json("")}}),
        20);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* genres = r.data.find("genres");
    if (!genres || genres->size() == 0) {
        replyHtml(ctx, ui_texts::kSearchNoResults);
        return;
    }
    if (!arg.empty()) {
        // /genre <name|id>: straight to that genre's chart tracks.
        std::string want = lowerStr(arg);
        for (const auto& g : genres->asArray()) {
            std::string name =
                g.find("name") ? g.find("name")->asString() : "";
            int64_t gid = g.find("id") ? g.find("id")->asInt() : 0;
            if (lowerStr(name) == want ||
                std::to_string(gid) == arg) {
                TgCallbackQuery cq;
                cq.chat_id = ctx.message.chat.id;
                cq.from = ctx.message.from;
                cq.has_message = false;
                cbSearch(cq, {"pl", "search", "genre",
                              std::to_string(gid),
                              std::to_string(ctx.message.from.id)});
                return;
            }
        }
        replyHtml(ctx, "Unknown genre. Send /genre for the list.");
        return;
    }
    std::string text = "<b>Genres</b> (Deezer charts)\nTap one for its top tracks.";
    InlineKeyboard kb;
    std::vector<InlineButton> row;
    for (const auto& g : genres->asArray()) {
        std::string name =
            g.find("name") ? g.find("name")->asString() : "";
        int64_t gid = g.find("id") ? g.find("id")->asInt() : 0;
        if (name.empty() || gid == 0) continue;
        row.push_back(InlineButton::callback(
            name, "pl:search:genre:" + std::to_string(gid) + ":" +
                      std::to_string(ctx.message.from.id)));
        if (row.size() == 2) {
            kb.push_back(row);
            row.clear();
        }
    }
    if (!row.empty()) kb.push_back(row);
    replyKb(ctx, text, kb);
}

bool Dispatcher::renderCollectionCard(const TgCallbackQuery& cq,
                                      const std::string& kind,
                                      const std::string& id) {
    Json body = Json::objectOf({
        {"type", Json("collection")},
        {"kind", Json(kind)},
        {"id", Json(id)},
        {"query", Json("")},
        {"limit", Json(static_cast<int64_t>(50))},
    });
    IpcResult r = ipc_.post("search", body, 20);
    if (!r.ok) {
        answerCb(cq, r.error_message, true);
        return false;
    }
    const Json* col = r.data.find("collection");
    const Json* results = r.data.find("results");
    std::string title = col && col->find("title")
                            ? col->find("title")->asString()
                            : kind;
    std::string artist = col && col->find("artist")
                             ? col->find("artist")->asString()
                             : "";
    if (!results || results->size() == 0) {
        answerCb(cq, ui_texts::kSearchNoResults, true);
        return false;
    }
    std::string text = "<b>" + ui_texts::htmlEscape(title) + "</b>";
    if (!artist.empty())
        text += " — " + ui_texts::htmlEscape(artist);
    text += "\n" + kind + " · " +
            std::to_string(results->size()) + " tracks (Deezer)\n";
    int i = 0;
    for (const auto& t : results->asArray()) {
        ++i;
        if (i > 20) {
            text += "… and " +
                    std::to_string(results->size() - 20) + " more\n";
            break;
        }
        std::string tt =
            t.find("title") ? t.find("title")->asString() : "";
        std::string ta =
            t.find("artist") ? t.find("artist")->asString() : "";
        text += std::to_string(i) + ". " + ui_texts::htmlEscape(tt);
        if (!ta.empty()) text += " — " + ui_texts::htmlEscape(ta);
        text += "\n";
    }
    std::string uid = std::to_string(cq.from.id);
    InlineKeyboard kb = {
        {InlineButton::callback(
             "Play all",
             "pl:search:playall:" + kind + ":" + id + ":" + uid,
             ButtonStyle::Primary),
         InlineButton::callback(
             "Download all",
             "pl:search:dlall:" + kind + ":" + id + ":" + uid)}};
    InlineKeyboard nums =
        searchResultsKeyboard(cq.from.id, title, *results, 1);
    for (auto& row : nums) kb.push_back(row);
    // Number picks resolve through the search session.
    storeSearchSession(cq.from.id, title, *results, cq.message_id);
    if (cq.has_message) {
        editCbCard(cq, text, kb);
    } else {
        CommandContext ctx;
        ctx.message.chat.id = cq.chat_id;
        ctx.message.from = cq.from;
        replyKb(ctx, text, kb);
    }
    answerCb(cq, "");
    return true;
}

// Download-all for a Deezer album/playlist/artist (lemonic
// spotifyHandlers download-all shape): one ZIP, honest failures.
void Dispatcher::deliverDeezerCollection(const TgCallbackQuery& cq,
                                         const std::string& kind,
                                         const std::string& id,
                                         const std::string& mode) {
    Json body = Json::objectOf({
        {"kind", Json(kind)},
        {"id", Json(id)},
        {"mode", Json(mode)},
        {"requested_by", Json(cq.from.id)},
        {"chat_id", Json(cq.chat_id)},
    });
    IpcResult r = ipc_.post("download/deezer", body, 300);
    if (!r.ok) {
        answerCb(cq, r.error_message, true);
        return;
    }
    const Json* count = r.data.find("count");
    int total = count ? static_cast<int>(count->asInt()) : 0;
    const Json* failed = r.data.find("failed");
    int nfailed = failed ? static_cast<int>(failed->size()) : 0;
    std::string note = std::to_string(total) + " tracks";
    if (nfailed > 0)
        note += ", " + std::to_string(nfailed) + " failed";
    if (const Json* tr = r.data.find("truncated");
        tr && tr->asBool())
        note += " (capped at 50)";
    if (mode == "files") {
        const Json* files = r.data.find("file_paths");
        int sent = 0;
        if (files) {
            for (const auto& f : files->asArray()) {
                std::string fp = f.asString();
                std::string err;
                if (!fp.empty() && std::filesystem::exists(fp) &&
                    tg_.sendAudioFile(cq.chat_id, fp, "", &err) >= 0)
                    ++sent;
            }
        }
        answerCb(cq, "Sent " + std::to_string(sent) + " of " + note +
                         ".");
        return;
    }
    const Json* path = r.data.find("file_path");
    std::string zip = path ? path->asString() : "";
    if (zip.empty() || !std::filesystem::exists(zip)) {
        answerCb(cq, "The ZIP file is not available.", true);
        return;
    }
    std::string err;
    if (tg_.sendFile(cq.chat_id, zip, "", &err) < 0) {
        answerCb(cq, err, true);
        return;
    }
    answerCb(cq, "Downloaded " + note + ".");
}

void Dispatcher::onDownload(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    std::string query = trim(ctx.args);
    if (query.empty()) {
        replyHtml(ctx, ui_texts::kDlUsage);
        return;
    }
    // Route by link type (§3.1 row 7, §10-D14 — mirrors the backend's
    // ClassifyQuery: source prefixes plus the providers' URL shapes).
    // Spotify links go to download.spotify (playlist links to the
    // playlist action); Deezer / TikTok / Navidrome / Soulseek links
    // go to their own download.* actions; everything else is a
    // YouTube search/download.
    std::string low = lowerStr(query);
    bool is_spotify = low.find("spotify.com") != std::string::npos ||
                      low.rfind("spotify:", 0) == 0;
    // Deezer: deezer.com/(track|album|playlist|artist)/<id> (the old
    // providers.py _DEEZER_RE) or the deezer: prefix.
    bool is_deezer = low.find("deezer.com") != std::string::npos ||
                     low.rfind("deezer:", 0) == 0;
    // TikTok: tiktok.com/@…/video/, tiktok.com/v/, vm./vt.tiktok.com/
    // (the old providers.py _TIKTOK_RE) or the tiktok: prefix.
    bool is_tiktok = low.find("tiktok.com") != std::string::npos ||
                     low.rfind("tiktok:", 0) == 0;
    // Navidrome: a self-hosted server URL has no fixed shape, so the
    // routable form is the navidrome: prefix (the backend's
    // ClassifyQuery routes navidrome:<id> the same way).
    bool is_navidrome = low.rfind("navidrome:", 0) == 0;
    // Soulseek: no URLs exist in Soulseek; the routable form is the
    // soulseek: prefix, and the text after it is the search query.
    bool is_soulseek = low.rfind("soulseek:", 0) == 0;
    bool playlist = is_spotify &&
                    (low.find("/playlist/") != std::string::npos ||
                     low.find(":playlist:") != std::string::npos ||
                     low.find("/album/") != std::string::npos ||
                     low.find(":album:") != std::string::npos);
    if (playlist) {
        // Spotify playlist/album: the user picks the delivery mode
        // first (Spotify-Loader §5.3) — the choice runs in cbDl.
        std::string run_id = mintRunId();
        store_.set("dlpick:" + run_id,
                   query + "\n" + std::to_string(ctx.message.chat.id));
        replyKb(ctx, ui_texts::kDlSpotifyOptions,
                ui_texts::dlSpotifyOptionsKeyboard(run_id));
        return;
    }
    std::string action = "download/youtube";
    Json body;
    if (is_spotify) {
        action = "download/spotify";
        body = Json::objectOf({
            {"url", Json(query)},
            {"requested_by", Json(ctx.message.from.id)},
        });
    } else if (is_deezer) {
        action = "download/deezer";
        body = Json::objectOf({
            {"query", Json(query)},
            {"requested_by", Json(ctx.message.from.id)},
        });
    } else if (is_tiktok) {
        action = "download/tiktok";
        body = Json::objectOf({
            {"url", Json(query)},
            {"requested_by", Json(ctx.message.from.id)},
        });
    } else if (is_navidrome) {
        action = "download/navidrome";
        body = Json::objectOf({
            {"url", Json(query)},
            {"requested_by", Json(ctx.message.from.id)},
        });
    } else if (is_soulseek) {
        // The "soulseek:" prefix is a routing marker, not search
        // text: the old provider splits the query on " - " into
        // artist/title, so the prefix must not ride along.
        action = "download/soulseek";
        body = Json::objectOf({
            {"query", Json(query.substr(std::string("soulseek:").size()))},
            {"requested_by", Json(ctx.message.from.id)},
        });
    } else {
        body = Json::objectOf({
            {"query", Json(query)},
            {"requested_by", Json(ctx.message.from.id)},
        });
    }
    // The backend records the requesting chat on the run (the
    // per-chat cancel flag, queue-port Tier 3 item 25): the core
    // sends chat_id so download.cancel_chat can cancel this run
    // without knowing its backend id.
    body.set("chat_id", Json(ctx.message.chat.id));
    // The client_run_id is the id on the Cancel button: the
    // backend records it as an alias for its run so the button
    // cancels THIS download via download.cancel (port group A
    // item 5, Yukki download.go per-session cancel) instead of
    // every live download in the chat. Minted here, before the
    // progress message, so body and button carry the same id.
    std::string run_id = mintRunId();
    body.set("client_run_id", Json(run_id));
    // Progress message, edited in place (§8): the download POST
    // runs on a worker thread (startDownloadWorker), so the main
    // thread keeps pumping TDLib updates and the Cancel button on
    // this message is answered mid-download. The core cannot poll
    // live percentages — the downloaders only reveal their run_id
    // in the POST response, by design (server.py). The message is
    // edited to the outcome, and the final IPC-4 snapshot is
    // fetched for the album checklist and the lossy prompt.
    store_.set("dlrun:" + run_id,
               "pending\n" + std::to_string(ctx.message.chat.id));
    InlineKeyboard cancel_kb = {{InlineButton::callback(
        ui_texts::kDlCancelBtn, ui_texts::cbDlCancel(run_id))}};
    int64_t progress_msg = replyKb(ctx, ui_texts::kDlFetching, cancel_kb);
    startDownloadWorker(ctx, action, body, query, run_id, progress_msg);
}

// The blocking download.* POST runs here, on a worker thread —
// never on the main thread, which must keep pumping TDLib updates
// so the Cancel button on the progress message is answered
// mid-download (queue-port Tier 3, item 25; same shape as
// startPlayWorker). IpcClient::call is multiplexed by request_id
// with its writes serialized, so a call from this thread is safe
// while the main thread makes its own calls. Nothing here touches
// TDLib or the store: the outcome is handed to the main thread,
// which renders it (finishDownload) exactly once.
void Dispatcher::startDownloadWorker(CommandContext ctx,
                                     std::string action, Json body,
                                     std::string query, std::string run_id,
                                     int64_t progress_msg) {
    workers_.launch([this, ctx, action, body, query, run_id, progress_msg] {
        IpcResult r = ipc_.post(action, body, 120);
        // Final IPC-4 snapshot for the album checklist + lossy
        // prompt: the server run id rides in the POST response.
        IpcResult snap;
        bool have_snap = false;
        {
            // Fetch the final snapshot on failure too: the
            // lossy gate fails the run with lossy_available on
            // the snapshot, and the error response carries no
            // run_id — the client_run_id alias resolves it
            // (backend retains the alias for finished runs).
            std::string server_run;
            if (r.ok) {
                if (const Json* rid = r.data.find("run_id"))
                    server_run = rid->asString();
            }
            if (server_run.empty()) server_run = run_id;
            snap = ipc_.get("/v1/download/progress?run_id=" +
                                server_run,
                            10);
            have_snap = snap.ok;
        }
        std::lock_guard<std::mutex> lk(work_mu_);
        pending_work_.push_back(
            [this, ctx, action, query, run_id, progress_msg, r, snap,
             have_snap] {
                finishDownload(ctx, action, query, run_id, progress_msg,
                               r, snap, have_snap);
            });
    });
}

void Dispatcher::finishDownload(const CommandContext& ctx,
                                const std::string& action,
                                const std::string& query,
                                const std::string& run_id,
                                int64_t progress_msg, const IpcResult& r,
                                const IpcResult& snap, bool have_snap) {
    auto edit_progress = [&](const std::string& text,
                             const InlineKeyboard& kb) {
        if (progress_msg <= 0) return;
        std::string err;
        tg_.editMessageText(ctx.message.chat.id, progress_msg, text,
                            kb.empty() ? InlineKeyboard{} : kb, &err);
    };
    if (!r.ok) {
        // Lossy gate: no FLAC, acceptable lossy exists. Offer
        // the prompt instead of a generic failure; Accept
        // re-issues the Soulseek download with accept_lossy.
        if (have_snap) {
            const Json* la = snap.data.find("lossy_available");
            if (la && la->asBool()) {
                std::string summary;
                if (const Json* ls = snap.data.find("lossy_summary"))
                    summary = ls->asString();
                store_.set("dllossy:" + run_id,
                           query + "\n" +
                               std::to_string(ctx.message.chat.id) +
                               "\n" +
                               std::to_string(ctx.message.from.id) +
                               "\n" + summary);
                edit_progress(
                    ui_texts::fmt(
                        ui_texts::kLossyPrompt,
                        {{"artist", ""},
                         {"title", ui_texts::htmlEscape(query)},
                         {"summary",
                          ui_texts::htmlEscape(summary)}}),
                    ui_texts::lossyKeyboard(run_id, summary));
                return;
            }
        }
        if (r.error_message == "cancelled by user") {
            // The Cancel button's download.cancel_chat landed: the
            // backend aborted the run (that exact string is the
            // download package's cancel reason). The tap already
            // edited the card to the same text; this re-edit is a
            // no-op when the message already reads it.
            edit_progress(ui_texts::kToastDlCancelled, InlineKeyboard{});
            return;
        }
        if (isNotAvailableYet(r.error_message)) {
            // Not available yet: keep the request so a Check Again
            // tap can re-run exactly this download (lemonic
            // replyWithSongNotAvailable).
            store_.set("dlretry:" + run_id,
                       action + "\n" + query + "\n" +
                           std::to_string(ctx.message.chat.id) + "\n" +
                           std::to_string(ctx.message.from.id));
            edit_progress(ui_texts::kDlNotAvailable,
                          ui_texts::dlRetryKeyboard(run_id));
            return;
        }
        edit_progress(ui_texts::dlFailedText(r.error_message),
                      InlineKeyboard{});
        return;
    }
    const Json* already = r.data.find("already_queued");
    if (already && already->asBool()) {
        edit_progress("Already queued — that download is "
                      "already running.",
                      InlineKeyboard{});
        return;
    }
    const Json* oversize = r.data.find("oversize");
    if (oversize && oversize->asBool()) {
        edit_progress("That file is over the 50 MB send cap — not "
                      "sent. There is no large-file send yet.",
                      InlineKeyboard{});
        return;
    }
    const Json* track = r.data.find("track");
    const Json* path = r.data.find("file_path");
    std::string file_path = path ? path->asString() : "";
    std::string artist =
        track && track->find("artist") ? track->find("artist")->asString()
                                       : "";
    std::string title =
        track && track->find("title") ? track->find("title")->asString()
                                      : query;
    // The server run id (for the IPC-4 final snapshot).
    std::string server_run;
    if (const Json* rid = r.data.find("run_id"))
        server_run = rid->asString();
    store_.set("dlrun:" + run_id,
               file_path + "\n" + std::to_string(ctx.message.chat.id) +
                   "\n" + artist + "\n" + title);
    if (!server_run.empty())
        store_.set("dlsrv:" + run_id, server_run);
    // Final IPC-4 snapshot: album checklist + lossy prompt trigger.
    bool lossy = false;
    std::string lossy_summary;
    if (have_snap) {
        if (const Json* la = snap.data.find("lossy_available"))
            lossy = la->asBool();
        if (const Json* ls = snap.data.find("lossy_summary"))
            lossy_summary = ls->asString();
    }
    if (lossy) {
        edit_progress(ui_texts::fmt(ui_texts::kLossyPrompt,
                                    {{"artist", ui_texts::htmlEscape(artist)},
                                     {"title", ui_texts::htmlEscape(title)},
                                     {"summary", ui_texts::htmlEscape(
                                                    lossy_summary)}}),
                      ui_texts::lossyKeyboard(run_id, lossy_summary));
        return;
    }
    if (file_path.empty() || !std::filesystem::exists(file_path)) {
        // The file is not on a filesystem the core can read (the
        // shared /data volume is a compose property): report the
        // path honestly instead of claiming a delivery.
        std::string text = ui_texts::kDlSuccess;
        if (track) text += " " + fmtTrack(*track);
        if (!file_path.empty()) text += "\nFile: " + file_path;
        edit_progress(text, InlineKeyboard{});
        return;
    }
    // beetube chat_music_download off (group chats): deliver a link
    // card instead of the audio file. No URL = say so plainly,
    // never silently send the file anyway.
    if (ctx.message.chat.id < 0 &&
        !settingsFor(ctx.message.chat.id).chat_music_download) {
        std::string link =
            track && track->find("url") ? track->find("url")->asString()
                                        : "";
        std::string text = "<b>" + ui_texts::htmlEscape(title) + "</b>";
        if (!artist.empty())
            text += " — " + ui_texts::htmlEscape(artist);
        text += "\nMusic download in chat is off for this chat.";
        if (!link.empty())
            text += "\n<a href=\"" + link + "\">Open track</a>";
        else
            text += "\nNo external link is available for this track.";
        edit_progress(text, InlineKeyboard{});
        return;
    }
    // Deliver the file with the Music163bot caption (§8), then offer
    // the FX picker on its own message.
    std::string caption =
        audioCaption(track, file_path, title, artist, bot_username_);
    std::string err;
    int64_t sent_id =
        tg_.sendAudioFile(ctx.message.chat.id, file_path, caption, &err);
    if (sent_id < 0) {
        edit_progress(ui_texts::dlFailedText(err), InlineKeyboard{});
        return;
    }
    if (track)
        captureFileId(ctx.message.chat.id, sent_id, *track,
                      ctx.message.from.id, file_path);
    edit_progress(ui_texts::kDlSuccess, InlineKeyboard{});
    replyKb(ctx,
            ui_texts::fmt(ui_texts::kDlFxPrompt,
                          {{"title", ui_texts::htmlEscape(title)}}),
            ui_texts::dlFxKeyboard(run_id));
}

// The Music163bot audio caption (§8), shared by /download and the
// /start spotify---- deep link: name/artists/album/ext/size/kbps/bot.
// sizeMB/kbps are pre-formatted here (ui_texts::fmt does plain
// substitution, no float formatting).
std::string Dispatcher::audioCaption(const Json* track,
                                     const std::string& file_path,
                                     const std::string& title,
                                     const std::string& artist,
                                     const std::string& bot_username) {
    return ui_texts::fmt(
        ui_texts::kAudioCaption,
        {{"name", ui_texts::htmlEscape(title)},
         {"artists", ui_texts::htmlEscape(artist)},
         {"album",
          ui_texts::htmlEscape(track && track->find("album")
                                   ? track->find("album")->asString()
                                   : "")},
         {"ext", [&] {
              size_t dot = file_path.find_last_of('.');
              return dot == std::string::npos
                         ? std::string("mp3")
                         : file_path.substr(dot + 1);
          }()},
         {"sizeMB", [&] {
              std::error_code ec;
              auto bytes = std::filesystem::file_size(file_path, ec);
              char buf[32];
              std::snprintf(buf, sizeof(buf), "%.2f",
                            ec ? 0.0 : bytes / 1000000.0);
              return std::string(buf);
          }()},
         {"kbps", [&] {
              std::error_code ec;
              auto bytes = std::filesystem::file_size(file_path, ec);
              int64_t dur = track && track->find("duration_sec")
                                ? track->find("duration_sec")->asInt()
                                : 0;
              char buf[32];
              std::snprintf(buf, sizeof(buf), "%.2f",
                            dur > 0 && !ec ? bytes * 8.0 / dur / 1000.0
                                           : 0.0);
              return std::string(buf);
          }()},
         {"bot", bot_username}});
}

// /start spotify----{id} (§13 lemonic): the [Open in Parlay Bot]
// button on an inline search result. Resolves the track to a URL —
// the stored inline results first (they carry url + source), else
// the id prefix — then downloads it like /download and sends the
// audio file in this chat. One-shot: no lossy prompt and no FX
// picker (those belong to the /download flow).
void Dispatcher::deepLinkDownload(const CommandContext& ctx,
                                  const std::string& track_id) {
    Json track;
    std::string url;
    if (loadInlineTrack(ctx.message.from.id, track_id, track)) {
        url = track.find("url") ? track.find("url")->asString() : "";
        if (url.empty() && track.find("stream_url"))
            url = track.find("stream_url")->asString();
    }
    if (url.empty()) {
        // Prefix fallback (the store may have been cleared since the
        // inline query). lemonic: ids cannot be resolved without the
        // stored result — they carry no URL of their own.
        if (track_id.rfind("spotify:", 0) == 0)
            url = "https://open.spotify.com/track/" + track_id.substr(8);
        else if (track_id.rfind("yt:", 0) == 0)
            url = "https://www.youtube.com/watch?v=" + track_id.substr(3);
    }
    if (url.empty()) {
        replyHtml(ctx, ui_texts::kDlDeepLinkExpired);
        return;
    }
    // Route by link type (same rule as /download): Spotify links to
    // download.spotify, everything else to download.youtube.
    std::string low = lowerStr(url);
    bool is_spotify = low.find("spotify.com") != std::string::npos ||
                      low.rfind("spotify:", 0) == 0;
    std::string action =
        is_spotify ? "download/spotify" : "download/youtube";
    Json body = is_spotify
                    ? Json::objectOf({
                          {"url", Json(url)},
                          {"requested_by", Json(ctx.message.from.id)},
                      })
                    : Json::objectOf({
                          {"query", Json(url)},
                          {"requested_by", Json(ctx.message.from.id)},
                      });
    int64_t progress_msg =
        replyKb(ctx, ui_texts::kDlFetching, InlineKeyboard{});
    auto edit_progress = [&](const std::string& text) {
        if (progress_msg <= 0) return;
        std::string err;
        tg_.editMessageText(ctx.message.chat.id, progress_msg, text,
                            InlineKeyboard{}, &err);
    };
    IpcResult r = ipc_.post(action, body, 120);
    if (!r.ok) {
        edit_progress(ui_texts::dlFailedText(r.error_message));
        return;
    }
    const Json* already = r.data.find("already_queued");
    if (already && already->asBool()) {
        edit_progress("Already queued — that download is "
                      "already running.");
        return;
    }
    const Json* oversize = r.data.find("oversize");
    if (oversize && oversize->asBool()) {
        edit_progress("That file is over the 50 MB send cap — not "
                      "sent. There is no large-file send yet.");
        return;
    }
    const Json* resp_track = r.data.find("track");
    const Json* path = r.data.find("file_path");
    std::string file_path = path ? path->asString() : "";
    std::string title =
        resp_track && resp_track->find("title")
            ? resp_track->find("title")->asString()
            : (track.find("title") ? track.find("title")->asString() : "");
    std::string artist =
        resp_track && resp_track->find("artist")
            ? resp_track->find("artist")->asString()
            : (track.find("artist") ? track.find("artist")->asString()
                                    : "");
    if (file_path.empty() || !std::filesystem::exists(file_path)) {
        std::string text = ui_texts::kDlSuccess;
        if (resp_track) text += " " + fmtTrack(*resp_track);
        if (!file_path.empty()) text += "\nFile: " + file_path;
        edit_progress(text);
        return;
    }
    std::string err;
    int64_t sent_id = tg_.sendAudioFile(
        ctx.message.chat.id, file_path,
        audioCaption(resp_track, file_path, title, artist, bot_username_),
        &err);
    if (sent_id < 0) {
        edit_progress(ui_texts::dlFailedText(err));
        return;
    }
    if (resp_track)
        captureFileId(ctx.message.chat.id, sent_id, *resp_track,
                      ctx.message.from.id, file_path);
    edit_progress(ui_texts::kDlSuccess);
}

// Chosen inline result upgrade (lemonic chosen_inline_result.ts):
// the sent article (no stream URL at search time) is edited in
// place into the real audio file once downloaded. Results that
// already carried audio, results without an inline_message_id
// (no keyboard), and unknown ids are left exactly as sent — the
// article + deep-link button remain the honest fallback. The
// download runs on a worker thread; the edit is queued onto the
// pump thread like finishDownload.
void Dispatcher::handleChosenInlineResult(
    const TgChosenInlineResult& chosen) {
    if (chosen.inline_message_id.empty() || chosen.result_id.empty())
        return;
    if (isBlUser(chosen.from.id) && !isOwner(chosen.from.id)) return;
    Json track;
    std::string url;
    if (loadInlineTrack(chosen.from.id, chosen.result_id, track)) {
        std::string stream = track.find("stream_url")
                                 ? track.find("stream_url")->asString()
                                 : "";
        if (!stream.empty()) return;  // already sent as audio
        url = track.find("url") ? track.find("url")->asString() : "";
    }
    if (url.empty()) {
        if (chosen.result_id.rfind("spotify:", 0) == 0)
            url = "https://open.spotify.com/track/" +
                  chosen.result_id.substr(8);
        else if (chosen.result_id.rfind("yt:", 0) == 0)
            url = "https://www.youtube.com/watch?v=" +
                  chosen.result_id.substr(3);
    }
    if (url.empty()) return;
    std::string low = lowerStr(url);
    bool is_spotify = low.find("spotify.com") != std::string::npos ||
                      low.rfind("spotify:", 0) == 0;
    std::string action =
        is_spotify ? "download/spotify" : "download/youtube";
    Json body = is_spotify
                    ? Json::objectOf({
                          {"url", Json(url)},
                          {"requested_by", Json(chosen.from.id)},
                      })
                    : Json::objectOf({
                          {"query", Json(url)},
                          {"requested_by", Json(chosen.from.id)},
                      });
    std::string inline_id = chosen.inline_message_id;
    std::string fallback_title =
        track.find("title") ? track.find("title")->asString() : "";
    std::string fallback_artist =
        track.find("artist") ? track.find("artist")->asString() : "";
    int64_t fallback_dur = track.find("duration_sec")
                               ? track.find("duration_sec")->asInt()
                               : 0;
    workers_.launch([this, action, body, inline_id, fallback_title,
                 fallback_artist, fallback_dur] {
        IpcResult r = ipc_.post(action, body, 180);
        std::lock_guard<std::mutex> lk(work_mu_);
        pending_work_.push_back(
            [this, r, inline_id, fallback_title, fallback_artist,
             fallback_dur] {
                if (!r.ok) {
                    std::cerr << "[inline] chosen-result upgrade "
                                 "download failed: "
                              << r.error_message << "\n";
                    return;
                }
                const Json* oversize = r.data.find("oversize");
                if (oversize && oversize->asBool()) return;
                const Json* resp_track = r.data.find("track");
                const Json* path = r.data.find("file_path");
                std::string file_path =
                    path ? path->asString() : "";
                if (file_path.empty() ||
                    !std::filesystem::exists(file_path))
                    return;
                std::string title =
                    resp_track && resp_track->find("title")
                        ? resp_track->find("title")->asString()
                        : fallback_title;
                std::string artist =
                    resp_track && resp_track->find("artist")
                        ? resp_track->find("artist")->asString()
                        : fallback_artist;
                int64_t dur =
                    resp_track && resp_track->find("duration_sec")
                        ? resp_track->find("duration_sec")->asInt()
                        : fallback_dur;
                std::string caption =
                    "<b>" + ui_texts::htmlEscape(title) + "</b>";
                if (!artist.empty())
                    caption += " - " + ui_texts::htmlEscape(artist);
                std::string err;
                if (!tg_.editInlineMessageAudio(
                        inline_id, file_path, title, artist, dur,
                        caption, InlineKeyboard{}, &err))
                    std::cerr << "[inline] chosen-result edit "
                                 "failed: "
                              << err << "\n";
            });
    });
}

// Deliver one Spotify playlist/album pick (cbDl zip / 1by1, §8).
void Dispatcher::deliverSpotifyCollection(const TgCallbackQuery& cq,
                                          const std::string& url,
                                          const std::string& mode) {
    Json body = Json::objectOf({
        {"url", Json(url)},
        {"mode", Json(mode)},
        {"requested_by", Json(cq.from.id)},
    });
    IpcResult r = ipc_.post("download/spotify-playlist", body,
                            300);
    if (!r.ok) {
        answerCb(cq, r.error_message, true);
        return;
    }
    const Json* oversize = r.data.find("oversize");
    if (oversize && oversize->asBool()) {
        answerCb(cq,
                 "That collection is over the 50 MB send cap — not "
                 "sent. There is no large-file send yet.",
                 true);
        return;
    }
    std::string kind = url.find("/album/") != std::string::npos ||
                               url.find(":album:") != std::string::npos
                           ? "album"
                           : "playlist";
    const Json* count = r.data.find("count");
    int total = count ? static_cast<int>(count->asInt()) : 0;
    if (mode == "zip") {
        const Json* path = r.data.find("file_path");
        std::string zip = path ? path->asString() : "";
        if (zip.empty() || !std::filesystem::exists(zip)) {
            answerCb(cq, "The ZIP file is not available.", true);
            return;
        }
        std::string err;
        if (tg_.sendFile(cq.chat_id, zip, "", &err) < 0) {
            answerCb(cq, err, true);
            return;
        }
        answerCb(cq, ui_texts::dlSpotifySuccessText(total, kind));
        return;
    }
    // One by one: every file in file_paths, in order.
    const Json* files = r.data.find("file_paths");
    int sent = 0;
    int skipped = 0;
    if (files) {
        for (const auto& f : files->asArray()) {
            std::string fp = f.asString();
            if (fp.empty() || !std::filesystem::exists(fp)) {
                ++skipped;
                continue;
            }
            std::error_code ec;
            if (std::filesystem::file_size(fp, ec) > 50 * 1024 * 1024) {
                ++skipped;
                continue;
            }
            std::string err;
            if (tg_.sendAudioFile(cq.chat_id, fp, "", &err) < 0)
                ++skipped;
            else
                ++sent;
        }
    }
    std::string text =
        ui_texts::dlSpotifySuccessText(sent, kind);
    if (skipped > 0)
        text += " (" + std::to_string(skipped) + " skipped — over the "
                "50 MB cap or unavailable)";
    answerCb(cq, text);
}

void Dispatcher::onRadio(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    std::string station = trim(ctx.args);
    if (station.empty()) {
        // List stations (radio.list). The service returns objects
        // (id/name/genre/stream_url), not bare strings.
        IpcResult r = ipc_.get("/v1/radio/stations", 10);
        if (!r.ok) {
            replyError(ctx, r);
            return;
        }
        std::string out = ui_texts::kRadioStationsHeader;
        const Json* stations = r.data.find("stations");
        if (stations) {
            for (const auto& s : stations->asArray()) {
                std::string name =
                    s.find("name") ? s.find("name")->asString() : "";
                std::string genre =
                    s.find("genre") ? s.find("genre")->asString() : "";
                std::string id =
                    s.find("id") ? s.find("id")->asString() : "";
                out += "\n" + ui_texts::radioStationLine(name, genre, id);
            }
        }
        out += "\n\n" + std::string(ui_texts::kRadioStationsFooter);
        replyHtml(ctx, out);
        return;
    }
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"station", Json(station)},
    });
    IpcResult r = ipc_.post("radio/start", body, 15);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* url = r.data.find("stream_url");
    if (!url || url->asString().empty()) {
        reply(ctx, "Radio service returned no stream URL.");
        return;
    }
    Json play = vcPlayBody(vcTarget(ctx), url->asString(),
                           ctx.message.from.id);
    IpcResult pr = vcCall(ctx, "play", play);
    if (!pr.ok) {
        replyError(ctx, pr);
        return;
    }
    // The backend's play is the play: it owns the call and the audio,
    // so a successful vc.play means the radio is really streaming.
    setCallActive(vcTarget(ctx), true);
    std::string name =
        r.data.find("station_name") ? r.data.find("station_name")->asString()
                                    : station;
    replyHtml(ctx,
              ui_texts::radioNowPlayingText(name, url->asString()));
}

void Dispatcher::onNewRadio(const CommandContext& ctx) {
    // Group only (§21): a radio belongs to a group voice chat.
    if (ctx.message.chat.id >= 0) {
        replyHtml(ctx, ui_texts::kRadioGroupOnly);
        return;
    }
    if (!canManageVc(ctx)) return;
    std::string station = trim(ctx.args);
    if (station.empty()) {
        replyHtml(ctx, ui_texts::kRadioNeedLink);
        return;
    }
    // A radio already exists for this chat -> point at /manage.
    IpcResult st = ipc_.get("/v1/radio/status?chat_id=" +
                                std::to_string(vcTarget(ctx)),
                            10);
    if (st.ok) {
        replyHtml(ctx, ui_texts::kRadioExists);
        return;
    }
    Json body = Json::objectOf({
        {"chat_id", Json(vcTarget(ctx))},
        {"station", Json(station)},
    });
    IpcResult r = ipc_.post("radio/start", body, 15);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    std::string name =
        r.data.find("station_name") ? r.data.find("station_name")->asString()
                                    : station;
    std::string stream =
        r.data.find("stream_url") ? r.data.find("stream_url")->asString()
                                  : "";
    std::string out = ui_texts::kRadioCreated;
    if (!stream.empty())
        out += "\n" + ui_texts::radioNowPlayingText(name, stream);
    replyHtml(ctx, out);
}

void Dispatcher::onDestroyRadio(const CommandContext& ctx) {
    if (ctx.message.chat.id >= 0) {
        replyHtml(ctx, ui_texts::kRadioGroupOnly);
        return;
    }
    if (!canManageVc(ctx)) return;
    Json body = Json::objectOf({{"chat_id", Json(vcTarget(ctx))}});
    IpcResult r = ipc_.post("radio/stop", body, 15);
    if (!r.ok) {
        if (r.error_code == "not_found") {
            replyHtml(ctx, ui_texts::kRadioNoRadio);
            return;
        }
        replyError(ctx, r);
        return;
    }
    replyHtml(ctx, ui_texts::kRadioDestroyed);
}

void Dispatcher::onManageRadio(const CommandContext& ctx) {
    if (ctx.message.chat.id >= 0) {
        replyHtml(ctx, ui_texts::kRadioGroupOnly);
        return;
    }
    if (!canManageVc(ctx)) return;
    IpcResult r = ipc_.get("/v1/radio/status?chat_id=" +
                               std::to_string(vcTarget(ctx)),
                           10);
    if (!r.ok) {
        if (r.error_code == "not_found") {
            replyHtml(ctx, ui_texts::kRadioNoRadio);
            return;
        }
        replyError(ctx, r);
        return;
    }
    std::string now_playing = "—";
    if (const Json* np = r.data.find("now_playing")) {
        if (np->isObject() && np->find("title"))
            now_playing = np->find("title")->asString();
        else if (np->isString())
            now_playing = np->asString();
    }
    if (now_playing == "—") {
        if (const Json* s = r.data.find("station"))
            now_playing = s->asString();
    }
    // "Live on" is the station itself: there is no per-chat live
    // page in the locked topology (no radio web UI), so the old
    // radio-js host URL rendered a dead link. The backend's status
    // response carries the station name.
    std::string station_name = "—";
    if (const Json* sn = r.data.find("station_name"))
        station_name = sn->asString();
    if (station_name == "—" || station_name.empty()) {
        if (const Json* stn = r.data.find("station"))
            station_name = stn->asString();
    }
    if (station_name.empty()) station_name = "—";
    replyHtml(ctx, ui_texts::fmt(ui_texts::kRadioManageCard,
                                 {{"loopType", "—"},
                                  {"created", "—"},
                                  {"nowPlaying",
                                   ui_texts::htmlEscape(now_playing)},
                                  {"autoplay", "—"},
                                  {"queueLen", "—"},
                                  {"host",
                                   ui_texts::htmlEscape(station_name)}}));
}

void Dispatcher::onShare(const CommandContext& ctx) {
    if (trim(ctx.args).empty()) {
        reply(ctx, "Usage: /share <song title or link>");
        return;
    }
    Json track = Json::objectOf({
        {"id", Json("query:" + trim(ctx.args))},
        {"title", Json(trim(ctx.args))},
        {"source", Json("youtube")},
    });
    Json body = Json::objectOf({
        {"created_by", Json(ctx.message.from.id)},
        {"track", track},
    });
    IpcResult r = ipc_.post("share", body, 15);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* link = r.data.find("link");
    const Json* token = r.data.find("token");
    std::string text = "Anonymous share link created:\n";
    if (link) text += link->asString() + "\n";
    if (token)
        text += "Token: <code>" + token->asString() + "</code>\n";
    text += "(No identity is attached to the link.)";
    // The share service is anonymous by design (token -> track only),
    // so the core keeps the creator mapping itself: /start share_<token>
    // and pl:share:mylink both need it (§22).
    if (token)
        store_.set("sharetok:" + token->asString(),
                   std::to_string(ctx.message.from.id));
    if (link)
        store_.set("sharelink:" + std::to_string(ctx.message.from.id),
                   link->asString());
    replyKb(ctx, text, ui_texts::shareHelpKeyboard());
}

void Dispatcher::onEngine(const CommandContext& ctx) {
    if (!isPrivate(ctx) &&
        !isChatAdmin(ctx.message.chat.id, ctx.message.from.id)) {
        replyHtml(ctx, ui_texts::kEngineOnlyAdmin);
        return;
    }
    // Engine selection is retired (Phase 2): there is one unified
    // backend over the persistent UDS socket, so there is no engine
    // to switch to or report. Any argument is ignored.
    reply(ctx, "Engine selection is retired — Parlay now runs a single "
               "unified backend, so there is no engine to switch. "
               "Playback, queue and voice all go through that backend.");
}

// --- handlers: playlists -----------------------------------------------------
namespace {
constexpr size_t kPlaylistMax = 100;  // NoxBeats DB::kPlaylistMax
// Max authorized users per chat: ArcMusic / TinaMusic / YukkiMusic-Go
// all default MAX_AUTH_USERS to 25 (NoxBeats defines no such limit;
// the 20 the core used before was an unverified assumption).
constexpr size_t kAuthMaxUsers = 25;

Json playlistOf(Store& store, int64_t user) {
    auto v = store.get("playlist:" + std::to_string(user));
    if (!v) return Json(Json::Array{});
    try {
        return Json::parse(*v);
    } catch (...) {
        return Json(Json::Array{});
    }
}
void savePlaylist(Store& store, int64_t user, const Json& list) {
    store.set("playlist:" + std::to_string(user), list.dump());
}

// Named playlists (Parvati/TgMusicBot model, §17): one list per user,
// each entry {id, name, songs: [track, ...]}. The list is user-scoped,
// so every playlist in it belongs to the caller by construction.
constexpr size_t kNamedPlaylistMax = 10;

Json namedPlaylistsOf(Store& store, int64_t user) {
    auto v = store.get("npl:" + std::to_string(user));
    if (!v) return Json(Json::Array{});
    try {
        return Json::parse(*v);
    } catch (...) {
        return Json(Json::Array{});
    }
}
void saveNamedPlaylists(Store& store, int64_t user, const Json& list) {
    store.set("npl:" + std::to_string(user), list.dump());
}
// Find a named playlist by id or by name (case-insensitive); returns
// the index, or -1 when absent.
long namedPlaylistIndex(const Json& list, const std::string& ref) {
    auto lower = [](std::string s) {
        for (char& c : s)
            c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
        return s;
    };
    std::string want = lower(ref);
    for (size_t i = 0; i < list.size(); ++i) {
        const Json& p = list.asArray()[i];
        const Json* id = p.find("id");
        const Json* name = p.find("name");
        if ((id && id->asString() == ref) ||
            (name && lower(name->asString()) == want))
            return static_cast<long>(i);
    }
    return -1;
}
}  // namespace

void Dispatcher::onAddPlaylist(const CommandContext& ctx) {
    int64_t user = ctx.message.from.id;
    std::string query = trim(ctx.args);
    Json list = playlistOf(store_, user);
    if (query.empty()) {
        // No argument: add the song playing now (group only).
        if (isPrivate(ctx)) {
            replyHtml(ctx, ui_texts::kAddPlaylistUsage);
            return;
        }
        Json np, track;
        if (!nowPlaying(vcTarget(ctx), np, track)) {
            replyHtml(ctx, ui_texts::kCtlNotStreaming);
            return;
        }
        std::string id = track.find("id") ? track.find("id")->asString() : "";
        if (id.empty()) {
            replyHtml(ctx, ui_texts::kPlaylistUnsupported);
            return;
        }
        for (const auto& item : list.asArray()) {
            const Json* iid = item.find("id");
            if (iid && iid->asString() == id) {
                replyHtml(ctx, ui_texts::kPlaylistDup);
                return;
            }
        }
        if (list.size() >= kPlaylistMax) {
            replyHtml(ctx,
                      ui_texts::playlistFullText(
                          static_cast<int>(kPlaylistMax)));
            return;
        }
        Json::Array arr = list.asArray();
        arr.push_back(track);
        savePlaylist(store_, user, Json(arr));
        replyHtml(ctx, ui_texts::playlistAddedText(
                           ui_texts::htmlEscape(fmtTrack(track)),
                           static_cast<int>(arr.size())));
        return;
    }
    // Resolve the query to a track via vc-ts search, then save it.
    Json body = Json::objectOf({
        {"query", Json(query)},
        {"source", Json("all")},
        {"limit", Json(static_cast<int64_t>(1))},
    });
    IpcResult r = ipc_.post("search", body, 20);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* results = r.data.find("results");
    if (!results || results->size() == 0) {
        replyHtml(ctx, ui_texts::kSearchNoResults);
        return;
    }
    Json track = results->asArray()[0];
    std::string id = track.find("id") ? track.find("id")->asString() : "";
    for (const auto& item : list.asArray()) {
        const Json* iid = item.find("id");
        if (iid && !id.empty() && iid->asString() == id) {
            replyHtml(ctx, ui_texts::kPlaylistDup);
            return;
        }
    }
    if (list.size() >= kPlaylistMax) {
        replyHtml(ctx,
                  ui_texts::playlistFullText(static_cast<int>(kPlaylistMax)));
        return;
    }
    Json::Array arr = list.asArray();
    arr.push_back(track);
    savePlaylist(store_, user, Json(arr));
    replyHtml(ctx, ui_texts::playlistAddedText(
                       ui_texts::htmlEscape(fmtTrack(track)),
                       static_cast<int>(arr.size())));
}

void Dispatcher::onPlaylist(const CommandContext& ctx) {
    Json list = playlistOf(store_, ctx.message.from.id);
    if (list.size() == 0) {
        replyHtml(ctx, ui_texts::kPlaylistEmpty);
        return;
    }
    std::string text = ui_texts::playlistHeaderText(
        displayName(ctx.message.from),
        static_cast<int>(list.size()));
    size_t i = 0;
    for (const auto& item : list.asArray()) {
        std::string line = std::to_string(++i) + ". " +
                           ui_texts::htmlEscape(fmtTrack(item)) + "\n";
        if (text.size() + line.size() > 3800) {
            --i;
            break;
        }
        text += line;
    }
    if (i < list.size())
        text += ui_texts::playlistMoreText(
            static_cast<int>(list.size() - i));
    text += ui_texts::kPlaylistFooter;
    replyHtml(ctx, text);
}

void Dispatcher::onRmPlaylist(const CommandContext& ctx) {
    int64_t user = ctx.message.from.id;
    std::string arg = lowerStr(trim(ctx.args));
    Json list = playlistOf(store_, user);
    bool all = ctx.command == "clearplaylist" || arg == "all";
    if (all) {
        size_t n = list.size();
        savePlaylist(store_, user, Json(Json::Array{}));
        replyHtml(ctx, n ? ui_texts::playlistClearedText(
                               static_cast<int>(n))
                         : ui_texts::kPlaylistEmpty);
        return;
    }
    if (arg.empty()) {
        replyHtml(ctx, ui_texts::kRmPlaylistUsage);
        return;
    }
    if (list.size() == 0) {
        replyHtml(ctx, ui_texts::kPlaylistEmpty);
        return;
    }
    size_t pos = 0;
    if (isDigits(arg) && arg.size() <= 4) {
        pos = std::stoul(arg);
    } else {
        for (size_t i = 0; i < list.size(); ++i) {
            const Json* title = list.asArray()[i].find("title");
            if (title && lowerStr(title->asString()).find(arg) !=
                             std::string::npos) {
                pos = i + 1;
                break;
            }
        }
    }
    if (pos < 1 || pos > list.size()) {
        replyHtml(ctx, ui_texts::kRmPlaylistNone);
        return;
    }
    Json::Array arr = list.asArray();
    std::string title = arr[pos - 1].find("title")
                            ? arr[pos - 1].find("title")->asString()
                            : "?";
    arr.erase(arr.begin() + (pos - 1));
    savePlaylist(store_, user, Json(arr));
    replyHtml(ctx, ui_texts::playlistRemovedText(
                       ui_texts::htmlEscape(title),
                       static_cast<int>(arr.size())));
}

void Dispatcher::onPlayPlaylist(const CommandContext& ctx) {
    if (!playAllowed(ctx, false)) return;
    Json list = playlistOf(store_, ctx.message.from.id);
    if (list.size() == 0) {
        replyHtml(ctx, ui_texts::kPlaylistEmpty);
        return;
    }
    auto words = splitArgs(ctx.args);
    bool shuffle = std::find(words.begin(), words.end(), "-s") != words.end();
    std::vector<Json> tracks;
    for (const auto& item : list.asArray()) tracks.push_back(item);
    if (shuffle) {
        std::random_device rd;
        std::mt19937 rng(rd());
        std::shuffle(tracks.begin(), tracks.end(), rng);
    }
    if (static_cast<int>(tracks.size()) > cfg_.queue_limit)
        tracks.resize(static_cast<size_t>(cfg_.queue_limit));
    // First track via /play, the rest queued (NoxBeats playlist_to_queue).
    Json first = tracks[0];
    Json body = vcPlayBody(
        vcTarget(ctx),
        first.find("title") ? first.find("title")->asString() : "",
        ctx.message.from.id);
    IpcResult r = vcCall(ctx, "play", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    // The backend's play is the play (see onPlay): a successful
    // vc.play means the first track is really playing.
    setCallActive(vcTarget(ctx), true);
    int queued = 0;
    std::vector<Json> added;
    for (size_t i = 1; i < tracks.size(); ++i) {
        Json add = Json::objectOf({
            {"chat_id", Json(vcTarget(ctx))},
            {"action", Json("add")},
            {"track", tracks[i]},
            {"requested_by", Json(ctx.message.from.id)},
        });
        IpcResult ar = vcCall(ctx, "queue", add);
        if (!ar.ok) {
            if (ar.error_message.find("already in the queue") !=
                std::string::npos)
                continue;  // duplicate admission: skip, keep going
            break;
        }
        ++queued;
        added.push_back(tracks[i]);
    }
    reply(ctx, "Playing your playlist: " + fmtTrack(first) +
                   (queued ? " (+" + std::to_string(queued) + " queued)" : ""));
    if (!added.empty()) {
        // Playlist remainder as a separate expandable blockquote
        // (queue-port Tier 3, item 24 — NoxBeats playlist_to_queue
        // / TgMusicBot handleMultipleTracks): every queued track +
        // totals, capped so the message stays well inside the
        // 32768-char rich limit.
        std::vector<std::string> lines;
        for (size_t i = 0; i < added.size(); ++i) {
            const Json& t = added[i];
            std::string title =
                t.find("title") ? t.find("title")->asString() : "?";
            int64_t dur = t.find("duration_sec")
                              ? t.find("duration_sec")->asInt()
                              : 0;
            lines.push_back(std::to_string(i + 1) + ". " +
                            ui_texts::htmlEscape(title) + " — " +
                            ui_texts::durationStr(dur));
        }
        replyHtml(ctx, ui_texts::playlistRemainderText(
                           lines, queued,
                           static_cast<int>(list.size())));
    }
}

// --- handlers: named playlists (Parvati/TgMusicBot model, §17) -------------
void Dispatcher::onCreatePlaylist(const CommandContext& ctx) {
    std::string name = trim(ctx.args);
    if (name.empty()) {
        replyHtml(ctx, ui_texts::kCreatePlaylistUsage);
        return;
    }
    int64_t user = ctx.message.from.id;
    Json list = namedPlaylistsOf(store_, user);
    if (list.size() >= kNamedPlaylistMax) {
        replyHtml(ctx, ui_texts::kNamedPlaylistLimit);
        return;
    }
    if (namedPlaylistIndex(list, name) >= 0) {
        replyHtml(ctx, ui_texts::namedPlaylistCreateFailText(
                           "a playlist with that name already exists"));
        return;
    }
    std::string id = mintRunId();
    Json::Array arr = list.asArray();
    arr.push_back(Json::objectOf({
        {"id", Json(id)},
        {"name", Json(name)},
        {"songs", Json(Json::Array{})},
    }));
    saveNamedPlaylists(store_, user, Json(arr));
    replyHtml(ctx, ui_texts::namedPlaylistCreatedText(
                       ui_texts::htmlEscape(name), id));
}

void Dispatcher::onDeletePlaylist(const CommandContext& ctx) {
    std::string ref = trim(ctx.args);
    if (ref.empty()) {
        replyHtml(ctx, "Usage: <code>/deleteplaylist &lt;name or ID&gt;</code>");
        return;
    }
    int64_t user = ctx.message.from.id;
    Json list = namedPlaylistsOf(store_, user);
    long idx = namedPlaylistIndex(list, ref);
    if (idx < 0) {
        replyHtml(ctx, ui_texts::kNamedPlaylistNotFound);
        return;
    }
    Json::Array arr = list.asArray();
    std::string name = arr[static_cast<size_t>(idx)].find("name")
                           ? arr[static_cast<size_t>(idx)]
                                 .find("name")
                                 ->asString()
                           : ref;
    arr.erase(arr.begin() + idx);
    saveNamedPlaylists(store_, user, Json(arr));
    replyHtml(ctx,
              ui_texts::namedPlaylistDeletedText(ui_texts::htmlEscape(name)));
}

void Dispatcher::onAddToPlaylist(const CommandContext& ctx) {
    // /addtoplaylist <playlist name or ID> <song name or link>
    std::string args = trim(ctx.args);
    size_t sp = args.find(' ');
    if (sp == std::string::npos) {
        replyHtml(ctx, "Usage: <code>/addtoplaylist &lt;playlist&gt; "
                       "&lt;song name or link&gt;</code>");
        return;
    }
    std::string ref = args.substr(0, sp);
    std::string query = trim(args.substr(sp + 1));
    int64_t user = ctx.message.from.id;
    Json list = namedPlaylistsOf(store_, user);
    long idx = namedPlaylistIndex(list, ref);
    if (idx < 0) {
        replyHtml(ctx, ui_texts::kNamedPlaylistNotFound);
        return;
    }
    Json body = Json::objectOf({
        {"query", Json(query)},
        {"source", Json("all")},
        {"limit", Json(static_cast<int64_t>(1))},
    });
    IpcResult r = ipc_.post("search", body, 20);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* results = r.data.find("results");
    if (!results || results->size() == 0) {
        replyHtml(ctx, ui_texts::kSearchNoResults);
        return;
    }
    Json track = results->asArray()[0];
    Json::Array arr = list.asArray();
    Json& pl = arr[static_cast<size_t>(idx)];
    Json songs = pl.find("songs") ? *pl.find("songs") : Json(Json::Array{});
    std::string id = track.find("id") ? track.find("id")->asString() : "";
    for (const auto& item : songs.asArray()) {
        const Json* iid = item.find("id");
        if (iid && !id.empty() && iid->asString() == id) {
            replyHtml(ctx, ui_texts::kPlaylistDup);
            return;
        }
    }
    if (songs.size() >= kPlaylistMax) {
        replyHtml(ctx,
                  ui_texts::playlistFullText(static_cast<int>(kPlaylistMax)));
        return;
    }
    Json::Array sarr = songs.asArray();
    sarr.push_back(track);
    pl.set("songs", Json(sarr));
    saveNamedPlaylists(store_, user, Json(arr));
    std::string pname = pl.find("name") ? pl.find("name")->asString() : ref;
    replyHtml(ctx, ui_texts::namedPlaylistAddedText(
                       ui_texts::htmlEscape(fmtTrack(track)),
                       ui_texts::htmlEscape(pname)));
}

void Dispatcher::onRemoveFromPlaylist(const CommandContext& ctx) {
    // /removefromplaylist <playlist name or ID> <song number>
    auto words = splitArgs(ctx.args);
    if (words.size() < 2) {
        replyHtml(ctx, "Usage: <code>/removefromplaylist &lt;playlist&gt; "
                       "&lt;song number&gt;</code>");
        return;
    }
    int64_t user = ctx.message.from.id;
    Json list = namedPlaylistsOf(store_, user);
    long idx = namedPlaylistIndex(list, words[0]);
    if (idx < 0) {
        replyHtml(ctx, ui_texts::kNamedPlaylistNotFound);
        return;
    }
    if (!isDigits(words[1])) {
        replyHtml(ctx, ui_texts::kNamedPlaylistBadNumber);
        return;
    }
    size_t n = std::stoul(words[1]);
    Json::Array arr = list.asArray();
    Json& pl = arr[static_cast<size_t>(idx)];
    Json songs = pl.find("songs") ? *pl.find("songs") : Json(Json::Array{});
    if (n < 1 || n > songs.size()) {
        replyHtml(ctx, ui_texts::kNamedPlaylistSongNotFound);
        return;
    }
    Json::Array sarr = songs.asArray();
    sarr.erase(sarr.begin() + (n - 1));
    pl.set("songs", Json(sarr));
    saveNamedPlaylists(store_, user, Json(arr));
    std::string pname = pl.find("name") ? pl.find("name")->asString() : words[0];
    replyHtml(ctx,
              ui_texts::namedPlaylistRemovedText(ui_texts::htmlEscape(pname)));
}

void Dispatcher::onPlaylistInfo(const CommandContext& ctx) {
    std::string ref = trim(ctx.args);
    if (ref.empty()) {
        replyHtml(ctx, "Usage: <code>/playlistinfo &lt;name or ID&gt;</code>");
        return;
    }
    int64_t user = ctx.message.from.id;
    Json list = namedPlaylistsOf(store_, user);
    long idx = namedPlaylistIndex(list, ref);
    if (idx < 0) {
        replyHtml(ctx, ui_texts::kNamedPlaylistNotFound);
        return;
    }
    const Json& pl = list.asArray()[static_cast<size_t>(idx)];
    std::string name = pl.find("name") ? pl.find("name")->asString() : ref;
    Json songs = pl.find("songs") ? *pl.find("songs") : Json(Json::Array{});
    std::string songs_text;
    if (songs.size() == 0) {
        songs_text = ui_texts::kPlaylistInfoEmpty;
    } else {
        size_t i = 0;
        for (const auto& item : songs.asArray()) {
            std::string line = std::to_string(++i) + ". " +
                               ui_texts::htmlEscape(fmtTrack(item)) + "\n";
            if (songs_text.size() + line.size() > 3800) {
                --i;
                break;
            }
            songs_text += line;
        }
        if (i < songs.size())
            songs_text += ui_texts::playlistMoreText(
                static_cast<int>(songs.size() - i));
    }
    replyHtml(ctx, ui_texts::fmt(ui_texts::kPlaylistInfoCard,
                                 {{"name", ui_texts::htmlEscape(name)},
                                  {"owner", ui_texts::htmlEscape(
                                                displayName(ctx.message.from))},
                                  {"count", std::to_string(songs.size())},
                                  {"songs", songs_text}}));
}

void Dispatcher::onMyPlaylists(const CommandContext& ctx) {
    Json list = namedPlaylistsOf(store_, ctx.message.from.id);
    if (list.size() == 0) {
        replyHtml(ctx, ui_texts::kMyPlaylistsNone);
        return;
    }
    std::string text;
    for (size_t i = 0; i < list.asArray().size(); ++i) {
        const auto& p = list.asArray()[i];
        std::string name = p.find("name") ? p.find("name")->asString() : "?";
        std::string id = p.find("id") ? p.find("id")->asString() : "";
        if (i == 0) {
            text = ui_texts::fmt(ui_texts::kMyPlaylistsHeader,
                                 {{"name", ui_texts::htmlEscape(name)},
                                  {"id", id}});
        } else {
            text += "\n" + ui_texts::htmlEscape(name) + " (<code>" + id +
                    "</code>)";
        }
    }
    replyHtml(ctx, text);
}

// --- handlers: settings / chat settings / autoplay --------------------------
void Dispatcher::onPlaymode(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    auto args = splitArgs(ctx.args);
    ui_texts::ChatSettings s = settingsFor(chat);
    std::string degraded = settingsLive(chat) ? "" : kSettingsDegradedSuffix;
    if (args.empty()) {
        reply(ctx, "Usage: /playmode admin|everyone (current: " +
                       s.play_mode + ")" + degraded);
        return;
    }
    std::string a = lowerStr(args[0]);
    bool admins = a == "admin" || a == "admins" || a == "adminonly";
    bool all = a == "everyone" || a == "all";
    if (!admins && !all) {
        reply(ctx, "Usage: /playmode admin|everyone (current: " +
                       s.play_mode + ")" + degraded);
        return;
    }
    if (!adminCheck(ctx)) return;
    if (!setSetting(chat, "play_mode",
                    Json(admins ? "admins" : "everyone"))) {
        reply(ctx, "Could not save play mode — the settings backend is "
                   "unreachable. Your change was not stored.");
        return;
    }
    replyHtml(ctx, admins ? ui_texts::kPlayModeAdmin
                          : ui_texts::kPlayModeEveryone);
}

void Dispatcher::onSettings(const CommandContext& ctx) {
    // Works in DM and group: edits this chat's settings.
    if (!adminCheck(ctx)) return;
    int64_t chat = vcTarget(ctx);
    std::string title = ctx.message.chat.title;
    if (title.empty())
        title = isPrivate(ctx) ? displayName(ctx.message.from)
                               : std::to_string(chat);
    store_.set("chat_title:" + std::to_string(chat), title);
    ui_texts::ChatSettings s = chatSettings(chat);
    std::string text = ui_texts::settingsPageText(title, chat, s, 0);
    if (!settingsLive(chat)) text += kSettingsDegradedSuffix;
    replyRich(ctx, rich_ui::settingsPageCard(
                       title, s, 0, ui_texts::settingsKeyboard(s, 0),
                       text));
}

void Dispatcher::onQuality(const CommandContext& ctx) {
    // DM and group: the quality card describes this chat's
    // effective Opus config.
    int64_t chat = vcTarget(ctx);
    auto args = splitArgs(ctx.args);
    if (!args.empty()) {
        // /quality off|on: flip the per-chat Opus DSP switch
        // (quality_dsp_enabled). Off = stock encoder behavior:
        // no custom Opus config is applied and every other
        // quality setting is ignored until it is turned back on.
        // Applies on next join, like every other quality
        // setting; a running call is untouched.
        std::string arg = lowerStr(args[0]);
        if (arg != "off" && arg != "on") {
            replyHtml(ctx, ui_texts::kQualityUsage);
            return;
        }
        if (!adminCheck(ctx)) return;
        bool enable = arg == "on";
        if (!setSetting(chat, "quality_dsp_enabled", Json(enable))) {
            replyHtml(ctx, ui_texts::kSettingsSaveFailed);
            return;
        }
        applyQualityLive(chat);
        replyHtml(ctx, enable ? ui_texts::kQualityDspOn
                              : ui_texts::kQualityDspOff);
        return;
    }
    ui_texts::QualityInfo q;
    if (!fetchQuality(chat, q)) {
        replyHtml(ctx, ui_texts::kQualityLoadFailed);
        return;
    }
    auto card = rich_ui::qualityCard(
        q, ui_texts::settingsQualityKeyboard(q, -1),
        ui_texts::qualityCardText(q));
    if (card.ok && replyRich(ctx, card) > 0) return;
    replyKb(ctx, ui_texts::qualityCardText(q),
            ui_texts::settingsQualityKeyboard(q, -1));
}

void Dispatcher::onLang(const CommandContext& ctx) {
    // TODO1-D locales 13 (NoxBeats set). Core control strings are
    // localized; untranslated card text falls back to English.
    auto args = splitArgs(ctx.args);
    int64_t chat = vcTarget(ctx);
    ui_texts::ChatSettings s = settingsFor(chat);
    std::string degraded = settingsLive(chat) ? "" : kSettingsDegradedSuffix;
    if (args.empty()) {
        std::string list;
        for (auto& c : locales::codes())
            list += (list.empty() ? "" : ", ") + c + " (" +
                    locales::name(c) + ")";
        reply(ctx, "Current language: " + s.language + " (" +
                       locales::name(s.language) +
                       ").\nAvailable: " + list +
                       "\nUsage: /lang <code>. Core control replies "
                       "use it; untranslated cards stay English." +
                       degraded);
        return;
    }
    std::string code = lowerStr(args[0]);
    if (!locales::supported(code)) {
        reply(ctx, "Language \"" + code +
                       "\" is not one of the 13 shipped locales. "
                       "Run /lang for the list.");
        return;
    }
    if (!adminCheck(ctx)) return;
    if (!setSetting(chat, "language", Json(code))) {
        reply(ctx, "Could not save the language — the settings backend "
                   "is unreachable. Your change was not stored.");
        return;
    }
    std::string text = locales::tr(code, "lang_set");
    size_t pos = text.find("{name}");
    if (pos != std::string::npos)
        text.replace(pos, 6, locales::name(code));
    reply(ctx, text);
}

void Dispatcher::onAdminmode(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    auto args = splitArgs(ctx.args);
    ui_texts::ChatSettings s = settingsFor(chat);
    std::string degraded = settingsLive(chat) ? "" : kSettingsDegradedSuffix;
    if (args.empty()) {
        int mode = s.admin_mode;
        reply(ctx, std::string("Admin mode: ") +
                       (mode == 1 ? "admins only"
                                  : mode == 2 ? "everyone"
                                              : "admins + authorized") +
                       ". Usage: /adminmode admin|adminauth|everyone" +
                       degraded);
        return;
    }
    if (!adminCheck(ctx)) return;
    std::string a = lowerStr(args[0]);
    int mode = -1;
    if (a == "admin" || a == "admins" || a == "adminonly") mode = 1;
    else if (a == "adminauth" || a == "auth" || a == "dj") mode = 0;
    else if (a == "everyone" || a == "all") mode = 2;
    if (mode < 0) {
        replyHtml(ctx, ui_texts::kAdminModeInvalid);
        return;
    }
    if (!setSetting(chat, "admin_mode", Json(static_cast<int64_t>(mode)))) {
        reply(ctx, "Could not save admin mode — the settings backend "
                   "is unreachable. Your change was not stored.");
        return;
    }
    replyHtml(ctx, ui_texts::adminModeUpdatedText(
                       mode == 1 ? "admins only"
                                 : mode == 2 ? "everyone"
                                             : "admins + authorized"));
}

void Dispatcher::onCmdDelete(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    auto args = splitArgs(ctx.args);
    ui_texts::ChatSettings s = settingsFor(chat);
    std::string degraded = settingsLive(chat) ? "" : kSettingsDegradedSuffix;
    if (args.empty() || (!flagOn(args[0]) && !flagOff(args[0]))) {
        reply(ctx, "Cmd delete is " + std::string(s.cmd_delete ? "on" : "off") +
                       ". Usage: /cmddelete on|off" + degraded);
        return;
    }
    if (!adminCheck(ctx)) return;
    if (!setSetting(chat, "cmd_delete", Json(flagOn(args[0])))) {
        reply(ctx, "Could not save cmd delete — the settings backend "
                   "is unreachable. Your change was not stored.");
        return;
    }
    reply(ctx, std::string("Cmd delete: ") +
                   (flagOn(args[0]) ? "on" : "off") + ".");
}

void Dispatcher::onCleanmode(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    // clean_mode split (Q7 blocker (b)): the core keeps ONE number —
    // the delay in minutes, 0 = off. The backend stores it as bool
    // clean_mode + int clean_delay_min and keeps the two in sync, so
    // the core posts only clean_delay_min.
    ui_texts::ChatSettings s = settingsFor(chat);
    std::string degraded = settingsLive(chat) ? "" : kSettingsDegradedSuffix;
    int cur = s.clean_delay_min;
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        replyHtml(ctx, ui_texts::fmt(ui_texts::kCleanModeStatus,
                                     {{"action", cur ? "on" : "off"},
                                      {"duration", std::to_string(cur)}}) +
                       degraded);
        return;
    }
    std::string a = lowerStr(args[0]);
    int minutes = 0;
    bool off = flagOff(a);
    if (flagOn(a)) minutes = cur ? cur : 15;
    else if (!off && isDigits(a)) minutes = std::stoi(a);
    if (!off && (minutes < 1 || minutes > 1440)) {
        reply(ctx, "Usage: /cleanmode on|off|<minutes 1-1440>");
        return;
    }
    if (!adminCheck(ctx)) return;
    if (!setSetting(chat, "clean_delay_min",
                    Json(static_cast<int64_t>(off ? 0 : minutes)))) {
        reply(ctx, "Could not save clean mode — the settings backend "
                   "is unreachable. Your change was not stored.");
        return;
    }
    if (off) {
        reply(ctx, "Clean mode off.");
        return;
    }
    reply(ctx, "Clean mode on: bot messages are deleted after " +
                   std::to_string(minutes) + " minute(s).");
}

void Dispatcher::onThumb(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    bool is_nothumb = ctx.command == "nothumb" || ctx.command == "nothumbs";
    auto args = splitArgs(ctx.args);
    ui_texts::ChatSettings s = settingsFor(chat);
    std::string degraded = settingsLive(chat) ? "" : kSettingsDegradedSuffix;
    if (args.empty() || (!flagOn(args[0]) && !flagOff(args[0]))) {
        bool on = s.thumbnails;
        replyHtml(ctx, ui_texts::fmt(ui_texts::kThumbStatus,
                                     {{"on", on ? "on" : "off"}}) +
                       degraded);
        return;
    }
    if (!canManageVc(ctx)) return;
    // /nothumb on -> thumbnails off; /thumbnail on -> thumbnails on.
    bool thumb_on = is_nothumb ? flagOff(args[0]) : flagOn(args[0]);
    if (!setSetting(chat, "thumbnails", Json(thumb_on))) {
        reply(ctx, "Could not save thumbnails — the settings backend "
                   "is unreachable. Your change was not stored.");
        return;
    }
    reply(ctx, thumb_on ? "Thumbnails enabled." : "Thumbnails disabled.");
}

void Dispatcher::onAutoplay(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    auto args = splitArgs(ctx.args);
    static const std::vector<std::string> langs = {"auto", "hindi", "english",
                                                   "punjabi", "tamil",
                                                   "telugu", "bengali",
                                                   "marathi"};
    static const std::vector<std::string> moods = {
        "any", "happy", "sad", "romantic", "party", "chill", "devotional"};
    ui_texts::ChatSettings s = settingsFor(chat);
    std::string degraded = settingsLive(chat) ? "" : kSettingsDegradedSuffix;
    // Wire "" means "any"; the status text displays it as auto/any.
    std::string lang = s.autoplay_lang.empty() ? "auto" : s.autoplay_lang;
    std::string mood = s.autoplay_mood.empty() ? "any" : s.autoplay_mood;
    if (args.empty()) {
        replyHtml(ctx, ui_texts::autoplayStatusText(s.autoplay, lang, mood) +
                       degraded);
        return;
    }
    if (!canManageVc(ctx)) return;
    std::string a = lowerStr(args[0]);
    if (a == "on" || a == "enable" || a == "start") {
        if (!setSetting(chat, "autoplay", Json(true))) {
            reply(ctx, "Could not save autoplay — the settings backend "
                       "is unreachable. Your change was not stored.");
            return;
        }
        replyKb(ctx, ui_texts::autoplayCardText(true),
                ui_texts::autoplayCardKeyboard(true));
    } else if (a == "off" || a == "disable" || a == "stop") {
        if (!setSetting(chat, "autoplay", Json(false))) {
            reply(ctx, "Could not save autoplay — the settings backend "
                       "is unreachable. Your change was not stored.");
            return;
        }
        replyKb(ctx, ui_texts::autoplayCardText(false),
                ui_texts::autoplayCardKeyboard(false));
    } else if ((a == "lang" || a == "language") && args.size() >= 2 &&
               std::find(langs.begin(), langs.end(), lowerStr(args[1])) !=
                   langs.end()) {
        // "auto" is the wire "" (any language).
        std::string v = lowerStr(args[1]);
        if (!setSetting(chat, "autoplay_lang",
                        Json(v == "auto" ? "" : v))) {
            reply(ctx, "Could not save autoplay language — the settings "
                       "backend is unreachable. Your change was not "
                       "stored.");
            return;
        }
        replyHtml(ctx, ui_texts::autoplayStatusText(
                           settingsFor(chat).autoplay, v, mood));
    } else if (a == "mood" && args.size() >= 2 &&
               std::find(moods.begin(), moods.end(), lowerStr(args[1])) !=
                   moods.end()) {
        // "any" is the wire "" (any mood).
        std::string v = lowerStr(args[1]);
        if (!setSetting(chat, "autoplay_mood",
                        Json(v == "any" ? "" : v))) {
            reply(ctx, "Could not save autoplay mood — the settings "
                       "backend is unreachable. Your change was not "
                       "stored.");
            return;
        }
        replyHtml(ctx, ui_texts::autoplayStatusText(
                           settingsFor(chat).autoplay, lang, v));
    } else {
        reply(ctx, "Usage: /autoplay on|off|lang <lang>|mood <mood>");
    }
}

void Dispatcher::onChannelplay(const CommandContext& ctx) {
    int64_t chat = ctx.message.chat.id;
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        int64_t cur = 0;
        try {
            cur = std::stoll(chatRtField(chat, "cplay", "0"));
        } catch (...) {
        }
        if (cur) {
            replyHtml(ctx, ui_texts::cplayStatusText(cur));
        } else {
            reply(ctx, "Usage: /channelplay <@channel | channel id | "
                       "disable>");
        }
        return;
    }
    if (!adminCheck(ctx)) return;
    std::string a = lowerStr(args[0]);
    if (a == "disable" || a == "off" || a == "none") {
        setChatRtField(chat, "cplay", "0");
        replyHtml(ctx, ui_texts::kCplayDisabled);
        return;
    }
    int64_t ch = 0;
    if (!args[0].empty() && args[0][0] == '@') {
        ch = tg_.getChatId(args[0]);
        if (ch == 0) {
            replyHtml(ctx, ui_texts::kCplayResolveFail);
            return;
        }
    } else {
        try {
            ch = std::stoll(args[0]);
        } catch (...) {
            replyHtml(ctx, ui_texts::kCplayInvalidTarget);
            return;
        }
    }
    if (ch >= 0 || ch == chat) {
        replyHtml(ctx, ui_texts::kCplayInvalidTarget);
        return;
    }
    // The bot must be an admin of the channel, and so must the linker.
    auto admins = tg_.getChatAdministrators(ch);
    if (admins.empty()) {
        replyHtml(ctx, ui_texts::kCplayNotAccessible);
        return;
    }
    int64_t me = bot_id_;
    bool bot_admin =
        std::find(admins.begin(), admins.end(), me) != admins.end();
    bool user_admin =
        std::find(admins.begin(), admins.end(), ctx.message.from.id) !=
        admins.end();
    if (!bot_admin) {
        replyHtml(ctx, ui_texts::kCplayNotAccessible);
        return;
    }
    if (!isSudo(ctx.message.from.id) && !user_admin) {
        replyHtml(ctx, ui_texts::kCplayOwnerRequired);
        return;
    }
    setChatRtField(chat, "cplay", std::to_string(ch));
    replyHtml(ctx, ui_texts::cplayEnabledText(ch));
}

// Ported flow: NoxBeats Bad/cmd/play.cpp ensure_assistant +
// TgMusicBot internal/calls/membership.go joinChatWithInvite.
bool Dispatcher::ensureAssistant(const CommandContext& ctx, int64_t vc) {
    int64_t ub = assistant_id_ ? assistant_id_
                 : cfg_.assistant_ids.empty() ? 0 : *cfg_.assistant_ids.begin();
    if (!ub) return true;
    std::string error;
    return ensureAssistantClient(assistant_, ub, vc, error, &ctx);
}

namespace {
// FLOOD_WAIT_<n> / FLOOD_PREMIUM_WAIT_<n> seconds, -1 = none.
int floodWaitSec(const std::string& msg) {
    for (const char* key : {"FLOOD_PREMIUM_WAIT_", "FLOOD_WAIT_"}) {
        size_t at = msg.find(key);
        if (at != std::string::npos) {
            try {
                return std::stoi(msg.substr(at + std::string(key).size()));
            } catch (...) {
                return -1;
            }
        }
    }
    return -1;
}
}  // namespace

// Leave up to max_leave inactive group/channel chats for one
// assistant (CHANNELS_TOO_MUCH recovery + /leaveall walk).
// Skips chats with an active Parlay call and keep_chat. Paced
// 1s between leaves (TgMusicBot leaveAll), flood waits slept
// (capped 60s) and retried twice.
int Dispatcher::leaveInactiveChats(TdLibClient& client,
                                   int64_t keep_chat, int max_leave) {
    Json list_req = Json::objectOf({
        {"@type", Json("getChats")},
        {"chat_list", Json::objectOf({{"@type", Json("chatListMain")}})},
        {"limit", Json(1000)},
    });
    Json resp = client.call(list_req, 30.0);
    const Json* ids = resp.find("chat_ids");
    if (!ids || !ids->isArray()) return 0;
    int left = 0;
    for (const Json& idj : ids->asArray()) {
        if (left >= max_leave) break;
        int64_t chat_id = idj.asInt();
        // Groups/supergroups/channels only: private/basic ids
        // are positive small / negative; supergroup+channel ids
        // are -100...; basic groups are negative. Skip private.
        if (chat_id > 0 || chat_id == keep_chat) continue;
        if (callActive(chat_id)) continue;
        for (int attempt = 0; attempt < 3; ++attempt) {
            Json req = Json::objectOf({
                {"@type", Json("leaveChat")},
                {"chat_id", Json(chat_id)},
            });
            Json r = client.call(req, 15.0);
            if (!r.isNull() && !TdLibClient::isError(r)) {
                ++left;
                break;
            }
            std::string msg = TdLibClient::errorMessage(r);
            if (msg.find("USER_NOT_PARTICIPANT") != std::string::npos ||
                msg.find("CHANNEL_PRIVATE") != std::string::npos ||
                msg.find("CHAT_ID_INVALID") != std::string::npos) {
                break;  // already out
            }
            int wait = floodWaitSec(msg);
            if (wait > 0 && attempt < 2) {
                std::this_thread::sleep_for(
                    std::chrono::seconds(wait > 60 ? 60 : wait));
                continue;
            }
            break;
        }
        std::this_thread::sleep_for(std::chrono::seconds(1));
    }
    return left;
}

bool Dispatcher::ensureAssistantClient(TdLibClient& client,
                                       int64_t account_id, int64_t vc,
                                       std::string& error,
                                       const CommandContext* ctx) {
    auto fail = [&](const std::string& msg) {
        error = msg;
        if (ctx) reply(*ctx, msg);
        return false;
    };
    if (!account_id) return true;
    std::string st = tg_.getChatMemberStatus(vc, account_id);
    if (st == "member" || st == "administrator" || st == "creator" ||
        st == "restricted_member")
        return true;
    if (st == "kicked" || st == "restricted") {
        if (!tg_.unbanChatMember(vc, account_id)) {
            return fail(
                "The assistant is banned/restricted here and I could "
                "not unban it. Make me admin with ban rights, then "
                "try again. (USER_BANNED_IN_CHANNEL)");
        }
    }
    if (!client.available() || !client.authorized()) {
        return fail("The assistant session is not available: " +
                    client.lastError());
    }
    // Join with recovery (Yukki chat_state.go): invite-hash
    // expired -> refetch once; CHANNELS_TOO_MUCH -> leave 5
    // inactive + retry once; flood <=10s sleep + retry same,
    // >10s surface so the backend rotates assistants.
    bool refetched = false, left_inactive = false, flood_retried = false;
    for (;;) {
        std::string err;
        std::string invite = tg_.createChatInviteLink(vc, &err);
        if (invite.empty()) {
            return fail(
                "The assistant is not in this group and I could not "
                "create an invite link. Make me admin with invite "
                "rights, then try again.");
        }
        if (ctx && !refetched && !left_inactive && !flood_retried)
            reply(*ctx, "Assistant is not in this group. Inviting it now...");
        Json req = Json::objectOf({
            {"@type", Json("joinChatByInviteLink")},
            {"invite_link", Json(invite)},
        });
        Json resp = client.call(req, 30.0);
        if (!resp.isNull() && !TdLibClient::isError(resp)) {
            std::this_thread::sleep_for(std::chrono::seconds(1));
            return true;
        }
        std::string msg = TdLibClient::errorMessage(resp);
        if (msg.find("USER_ALREADY_PARTICIPANT") != std::string::npos)
            return true;
        if (msg.find("INVITE_REQUEST_SENT") != std::string::npos) {
            if (tg_.approveChatJoinRequest(vc, account_id)) {
                std::this_thread::sleep_for(std::chrono::seconds(1));
                return true;
            }
            return fail(
                "Assistant sent a join request but I could not "
                "approve it. Make me admin with approve rights, "
                "then try again. (INVITE_REQUEST_SENT)");
        }
        if ((msg.find("INVITE_HASH_EXPIRED") != std::string::npos ||
             msg.find("INVITE_HASH_INVALID") != std::string::npos) &&
            !refetched) {
            refetched = true;
            continue;
        }
        if ((msg.find("CHANNELS_TOO_MUCH") != std::string::npos ||
             msg.find("USER_CHANNELS_TOO_MUCH") != std::string::npos) &&
            !left_inactive) {
            left_inactive = true;
            leaveInactiveChats(client, vc, 5);
            continue;
        }
        int wait = floodWaitSec(msg);
        if (wait > 0 && wait <= 10 && !flood_retried) {
            flood_retried = true;
            std::this_thread::sleep_for(std::chrono::seconds(wait));
            continue;
        }
        return fail("Assistant could not join this group: " + msg);
    }
}

// /clearass (TgMusicBot clearAssistants, sudo): drop every
// per-chat assistant assignment + eviction in the backend.
void Dispatcher::onClearAss(const CommandContext& ctx) {
    IpcResult r = vcCall(ctx, "vc.clearass", Json::objectOf({}));
    if (!r.ok) {
        reply(ctx, "Could not clear assistant assignments: " +
                       r.describe());
        return;
    }
    int64_t cleared = r.data.find("cleared_assignments")
                          ? r.data.find("cleared_assignments")->asInt()
                          : 0;
    reply(ctx, "Cleared " + std::to_string(cleared) +
                   " assistant assignment(s). Chats will pick a "
                   "healthy assistant on next join.");
}

// /leaveall (TgMusicBot leaveAll, sudo): stop live calls in the
// backend, then every pool assistant leaves every group/channel
// it is in (active-call chats skipped by the walk itself after
// the backend stop; pacing/flood handling in leaveInactiveChats).
void Dispatcher::onLeaveAll(const CommandContext& ctx) {
    reply(ctx, "Assistants leaving all chats...");
    IpcResult r = vcCall(ctx, "vc.leaveall", Json::objectOf({}));
    int64_t stopped = 0;
    if (r.ok && r.data.find("calls_stopped"))
        stopped = r.data.find("calls_stopped")->asInt();
    std::vector<TdLibClient*> clients;
    if (pool_) {
        clients = pool_->assistants();
    } else {
        clients.push_back(&assistant_);
    }
    int left = 0;
    for (TdLibClient* client : clients) {
        if (client->available() && client->authorized())
            left += leaveInactiveChats(*client, 0, 100000);
    }
    reply(ctx, "Assistants left " + std::to_string(left) +
                   " chat(s); " + std::to_string(stopped) +
                   " live call(s) stopped.");
}

void Dispatcher::onUserbot(const CommandContext& ctx) {
    int64_t chat = ctx.message.chat.id;
    int64_t target = 0;
    if (ctx.via_channel) {
        try {
            target = std::stoll(chatRtField(chat, "cplay", "0"));
        } catch (...) {
        }
        if (!target) {
            replyHtml(ctx, ui_texts::kCplayNotLinked);
            return;
        }
    }
    if (callActive(chat)) {
        reply(ctx, "The assistant is already in a call here.");
        return;
    }
    int64_t vc = target ? target : chat;
    // If assistant ids are configured, check membership first.
    if (!cfg_.assistant_ids.empty()) {
        int64_t ub = *cfg_.assistant_ids.begin();
        std::string st = tg_.getChatMemberStatus(vc, ub);
        if (st == "member" || st == "administrator" || st == "creator" || st == "restricted_member") {
            reply(ctx, ui_texts::userbotAlreadyText("The assistant"));
            return;
        }
    }
    if (!assistant_.available() || !assistant_.authorized()) {
        reply(ctx, "The assistant session is not available here: " +
                       assistant_.lastError() +
                       ". Add the assistant user account to the chat "
                       "manually, or configure TD_API_ID/TD_API_HASH "
                       "for the assistant TDLib session.");
        return;
    }
    if (ensureAssistant(ctx, vc))
        reply(ctx, ui_texts::userbotAlreadyText("The assistant"));
}

// --- handlers: admin / sudo / broadcast / tools --------------------------------
void Dispatcher::onAuth(const CommandContext& ctx) {
    if (!adminCheck(ctx)) return;
    auto user = extractUserId(ctx);
    if (!user) {
        replyHtml(ctx, ui_texts::fmt(ui_texts::kAuthNoUser,
                                     {{"cmd", "/" + ctx.command}}));
        return;
    }
    int64_t chat = vcTarget(ctx);
    if (ctx.command == "auth") {
        if (isChatAdmin(chat, *user)) {
            replyHtml(ctx, ui_texts::kAuthIsAdmin);
            return;
        }
        if (*user == ctx.message.from.id || isOwner(*user)) {
            replyHtml(ctx, ui_texts::kAuthCannot);
            return;
        }
        auto auth = store_.smembers("auth:" + std::to_string(chat));
        if (std::find(auth.begin(), auth.end(), std::to_string(*user)) !=
            auth.end()) {
            replyHtml(ctx, ui_texts::kAuthAlready);
            return;
        }
        if (auth.size() >= kAuthMaxUsers) {
            replyHtml(ctx, ui_texts::authLimitText(
                               static_cast<int>(kAuthMaxUsers)));
            return;
        }
        store_.sadd("auth:" + std::to_string(chat), std::to_string(*user));
        replyHtml(ctx, ui_texts::authAddedText(
                           ui_texts::htmlEscape(tg_.getUserMention(*user)),
                           static_cast<int>(auth.size()) + 1,
                           static_cast<int>(kAuthMaxUsers)));
    } else {
        auto auth = store_.smembers("auth:" + std::to_string(chat));
        if (std::find(auth.begin(), auth.end(), std::to_string(*user)) ==
            auth.end()) {
            reply(ctx, "That user is not authorized in this chat.");
            return;
        }
        store_.srem("auth:" + std::to_string(chat), std::to_string(*user));
        replyHtml(ctx, ui_texts::authRemovedText(
                           ui_texts::htmlEscape(tg_.getUserMention(*user))));
    }
}

void Dispatcher::onAuthlist(const CommandContext& ctx) {
    if (!adminCheck(ctx)) return;
    auto auth = store_.smembers("auth:" + std::to_string(vcTarget(ctx)));
    if (auth.empty()) {
        replyHtml(ctx, ui_texts::kAuthlistEmpty);
        return;
    }
    std::vector<std::pair<std::string, int64_t>> users;
    for (const auto& u : auth) {
        try {
            int64_t id = std::stoll(u);
            users.emplace_back(tg_.getUserMention(id), id);
        } catch (...) {
        }
        if (users.size() >= kAuthMaxUsers) break;
    }
    replyKb(ctx, ui_texts::authlistText(
                     users, static_cast<int>(kAuthMaxUsers)),
            ui_texts::authlistKeyboard(vcTarget(ctx), users));
}

void Dispatcher::onAdmincache(const CommandContext& ctx) {
    static std::mutex mu;
    static std::map<int64_t, std::chrono::steady_clock::time_point> hist;
    {
        std::lock_guard<std::mutex> lk(mu);
        auto it = hist.find(ctx.message.from.id);
        auto now = std::chrono::steady_clock::now();
        if (it != hist.end() && now < it->second) {
            auto remain = std::chrono::duration_cast<std::chrono::seconds>(
                              it->second - now)
                              .count();
            reply(ctx, ui_texts::reloadCooldownText(
                           ui_texts::mmss(remain)));
            return;
        }
        hist[ctx.message.from.id] = now + std::chrono::minutes(10);
    }
    cachedAdmins(ctx.message.chat.id, true);
    reply(ctx, ui_texts::kReloadShortOk);
}

void Dispatcher::onRmcache(const CommandContext& ctx) {
    // /rmcache (Music163bot-Go adminOnly /rmcache): clear the
    // backend's per-track cache via cache.clear (Phase 3, §9-E7). No
    // name clears the whole cache (scope "all"); a name clears one
    // entry (scope "track"). A backend refusal is answered with the
    // backend's exact error, never a fake success.
    Json body = Json::objectOf({});
    if (!trim(ctx.args).empty()) {
        body.set("scope", Json("track"));
        body.set("name", Json(trim(ctx.args)));
    }
    IpcResult r = ipc_.post("cache.clear", body, 30);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    bool cleared = false;
    if (const Json* c = r.data.find("cleared")) cleared = c->asBool();
    if (!cleared) {
        reply(ctx, "Cache is already empty.");
        return;
    }
    std::string out = "Cache cleared.";
    if (const Json* names = r.data.find("names")) {
        if (names->isArray() && names->size() > 0)
            out += " " + std::to_string(names->size()) +
                   " entries removed.";
    }
    reply(ctx, out);
}

void Dispatcher::onScan(const CommandContext& ctx) {
    // /scan (music-bot-navidrome cmd_scan): trigger a Navidrome
    // library rescan via library.scan (Phase 3, §9-E5). The scan
    // itself is async on the Navidrome side; the backend answers
    // {triggered, error?, tracks_found?}. A not-configured backend
    // answers honestly with the locked not-configured text, and any
    // other refusal is answered with the backend's exact error —
    // never a fake "triggered".
    IpcResult r = ipc_.post("library.scan", Json::objectOf({}), 30);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    bool triggered = false;
    if (const Json* t = r.data.find("triggered")) triggered = t->asBool();
    if (!triggered) {
        std::string err;
        if (const Json* e = r.data.find("error")) err = e->asString();
        if (err == "not configured") {
            reply(ctx, "Library scan not configured "
                       "(NAVIDROME_USER/NAVIDROME_PASS not set).");
            return;
        }
        if (!err.empty()) {
            reply(ctx, "Library scan failed: " + err + ".");
            return;
        }
        reply(ctx, "Library scan not triggered.");
        return;
    }
    std::string out = "Library scan triggered.";
    if (const Json* n = r.data.find("tracks_found"))
        out += " " + std::to_string(n->asInt()) + " tracks found.";
    reply(ctx, out);
}

void Dispatcher::onShareScan(const CommandContext& ctx) {
    // /sharescan (music-bot-navidrome cmd_share_scan): trigger (or
    // schedule) an slskd share rescan via library.sharescan (Phase 3,
    // §9-E6). The backend answers {triggered, scheduled_in_min?}: a
    // 409 from slskd (scan already running) comes back as
    // triggered:false with no minute estimate, which is reported
    // honestly instead of inventing one.
    IpcResult r =
        ipc_.post("library.sharescan", Json::objectOf({}), 30);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    bool triggered = false;
    if (const Json* t = r.data.find("triggered")) triggered = t->asBool();
    if (!triggered) {
        const Json* m = r.data.find("scheduled_in_min");
        if (m && !m->isNull())
            reply(ctx, "slskd share scan scheduled in ~" +
                           std::to_string(m->asInt()) + "m.");
        else
            reply(ctx, "slskd share scan already in progress.");
        return;
    }
    reply(ctx, "slskd share scan triggered.");
}

void Dispatcher::onBlacklist(const CommandContext& ctx) {
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        reply(ctx, "Usage: /blacklist <user id | @username | chat id>");
        return;
    }
    int64_t id = 0;
    const std::string& a = args[0];
    if (!a.empty() && a[0] == '@') {
        id = tg_.getChatId(a);
        if (id == 0) {
            reply(ctx, "Cannot resolve that user/chat.");
            return;
        }
    } else {
        try {
            id = std::stoll(a);
        } catch (...) {
            reply(ctx, "Invalid id.");
            return;
        }
    }
    bool is_chat = std::to_string(id).rfind("-100", 0) == 0;
    if (ctx.command == "blacklist") {
        if (isBlChat(id) || isBlUser(id)) {
            reply(ctx, "Already blacklisted.");
            return;
        }
        if (!is_chat) store_.sadd("bl_users", std::to_string(id));
        store_.sadd("bl_chats", std::to_string(id));
        if (is_chat) {
            replyHtml(ctx, "Chat blocked: <code>" + std::to_string(id) +
                               "</code>");
        } else {
            replyHtml(ctx, ui_texts::blBlockedUserText(id));
        }
    } else {
        if (!isBlChat(id) && !isBlUser(id)) {
            reply(ctx, "Not blacklisted.");
            return;
        }
        if (!is_chat) store_.srem("bl_users", std::to_string(id));
        store_.srem("bl_chats", std::to_string(id));
        replyHtml(ctx, "Removed <code>" + std::to_string(id) +
                           "</code> from the blacklist.");
    }
}

void Dispatcher::onBlacklisted(const CommandContext& ctx) {
    auto chats = store_.smembers("bl_chats");
    auto users = store_.smembers("bl_users");
    std::string out = ui_texts::kBlacklistTitle;
    out += "\nChats (" + std::to_string(chats.size()) + ") and users (" +
           std::to_string(users.size()) + "):\n";
    for (const auto& c : chats) out += "chat <code>" + c + "</code>\n";
    for (const auto& u : users) out += "user <code>" + u + "</code>\n";
    if (out.size() > 3500) out = out.substr(0, 3500) + "\n...";
    replyHtml(ctx, out);
}

void Dispatcher::onAddSudo(const CommandContext& ctx) {
    auto user = extractUserId(ctx);
    if (!user) {
        reply(ctx, "Reply to a user or give a user id/@username.");
        return;
    }
    if (ctx.command == "addsudo") {
        if (*user == ctx.message.from.id) {
            replyHtml(ctx, ui_texts::kSudoSelfJoke);
            return;
        }
        if (isSudo(*user)) {
            reply(ctx, "That user is already a sudo user.");
            return;
        }
        store_.sadd("sudoers", std::to_string(*user));
        reply(ctx, "Added sudo user " + std::to_string(*user) + ".");
    } else {
        if (isOwner(*user)) {
            replyHtml(ctx, ui_texts::kSudoOwnerRemoveBlock);
            return;
        }
        if (!isSudo(*user)) {
            reply(ctx, "That user is not a sudo user (or is the owner).");
            return;
        }
        store_.srem("sudoers", std::to_string(*user));
        reply(ctx, "Removed sudo user " + std::to_string(*user) + ".");
    }
}

void Dispatcher::onListSudo(const CommandContext& ctx) {
    std::string out = ui_texts::kSudoHeader;
    out += "\nOwner: ";
    out += cfg_.owner_id ? std::to_string(cfg_.owner_id) : "(unset)";
    out += "\n";
    auto sudoers = store_.smembers("sudoers");
    if (sudoers.empty()) {
        out += ui_texts::kSudoNoExtra;
    } else {
        out += "Sudo users:\n";
        for (const auto& s : sudoers) out += "- " + s + "\n";
    }
    replyHtml(ctx, out);
}

void Dispatcher::onActiveVc(const CommandContext& ctx) {
    auto keys = store_.keys("call:");
    if (keys.empty()) {
        reply(ctx, ui_texts::kActiveStreamsEmpty);
        return;
    }
    if (ctx.command == "ac") {
        replyHtml(ctx, ui_texts::activeChatsText(
                           static_cast<int>(keys.size())));
        return;
    }
    std::string out = std::string(ui_texts::kActiveStreamsHeader) + "\n";
    int i = 1;
    for (const auto& key : keys) {
        int64_t chat = 0;
        try {
            chat = std::stoll(key.substr(5));
        } catch (...) {
            continue;
        }
        Json np, track;
        std::string title = "-";
        if (nowPlaying(chat, np, track) && track.find("title"))
            title = track.find("title")->asString();
        out += std::to_string(i++) + ". " + std::to_string(chat) + " — " +
               ui_texts::htmlEscape(title) + "\n";
        if (out.size() > 3500) break;
    }
    replyHtml(ctx, out);
}

void Dispatcher::onBroadcast(const CommandContext& ctx) {
    if (!ctx.message.has_reply_to) {
        reply(ctx, "Reply to a message to broadcast it.");
        return;
    }
    auto words = splitArgs(ctx.args);
    bool copy = std::find(words.begin(), words.end(), "-copy") != words.end();
    bool nochat =
        std::find(words.begin(), words.end(), "-nochat") != words.end();
    bool to_users =
        std::find(words.begin(), words.end(), "-user") != words.end();
    std::set<int64_t> targets;
    if (!nochat) {
        for (const auto& c : store_.smembers("chats")) {
            try {
                targets.insert(std::stoll(c));
            } catch (...) {
            }
        }
    }
    if (to_users) {
        for (const auto& u : store_.smembers("users")) {
            try {
                targets.insert(std::stoll(u));
            } catch (...) {
            }
        }
    }
    int64_t sent_id = reply(ctx, "Broadcasting to " +
                                     std::to_string(targets.size()) +
                                     " chats/users...");
    // Attach the cancel keyboard (§18); cbBcast sets bcast_cancel_.
    if (sent_id > 0) {
        std::string kb_err;
        tg_.editMessageReplyMarkup(
            ctx.message.chat.id, sent_id,
            ui_texts::bcastKeyboard(), &kb_err);
    }
    bcast_running_.store(true);
    bcast_cancel_.store(false);
    int count = 0, failed = 0;
    // Delivered (chat, message) pairs for the cleanup button
    // (item 6): only pairs with a known message id can be deleted
    // later, so unknown-id deliveries count but are not recorded.
    std::vector<std::pair<int64_t, int64_t>> delivered;
    // One id per line, after a header that says what the failure
    // was: the TDLib forward/copy calls return only
    // success/failure, so no per-chat error text exists to list —
    // each id below is a chat that rejected the broadcast.
    std::string failures =
        "# chats that rejected the broadcast (forward/copy failed; "
        "TDLib returns no per-chat error text)\n";
    for (int64_t target : targets) {
        if (bcast_cancel_.load()) break;
        int64_t delivered_id = -1;
        if (copy)
            delivered_id = tg_.copyMessageId(
                target, ctx.message.chat.id,
                ctx.message.reply_to_message_id);
        else
            delivered_id = tg_.forwardMessageId(
                target, ctx.message.chat.id,
                ctx.message.reply_to_message_id);
        if (delivered_id >= 0) {
            ++count;
            if (delivered_id > 0)
                delivered.emplace_back(target, delivered_id);
        } else {
            ++failed;
            failures += std::to_string(target) + "\n";
        }
        std::this_thread::sleep_for(std::chrono::milliseconds(200));
    }
    bool cancelled = bcast_cancel_.load();
    bcast_running_.store(false);
    bcast_cancel_.store(false);
    // Clear the cancel keyboard from the progress message.
    if (sent_id > 0) {
        std::string kb_err;
        tg_.editMessageReplyMarkup(ctx.message.chat.id, sent_id,
                                   InlineKeyboard{}, &kb_err);
    }
    std::string text = cancelled
                           ? ui_texts::kBcastCancelDone
                           : "Broadcast done: " + std::to_string(count) +
                                 " delivered, " + std::to_string(failed) +
                                 " failed.";
    if (failed && sent_id > 0) {
        // Failures go out as an errors.txt attachment (NoxBeats
        // behaviour), not inline: a big fan-out can fail on hundreds
        // of chats and the inline list was truncated at 3000 chars.
        // If the upload itself fails, fall back to the inline list
        // rather than silently losing the ids.
        std::string doc_err;
        std::string caption =
            "Broadcast failures (" + std::to_string(failed) + " chats):";
        if (tg_.sendDocument(ctx.message.chat.id, "errors.txt", failures,
                             caption, &doc_err) < 0) {
            text += "\nFailed ids (errors.txt upload failed: " + doc_err +
                    "):\n" + failures.substr(0, 3000);
        }
    }
    // Persist the delivered pairs so the cleanup button works
    // after a core restart too (one "chat:message" per line).
    {
        std::string record;
        for (const auto& d : delivered) {
            record += std::to_string(d.first) + ":" +
                      std::to_string(d.second) + "\n";
        }
        store_.set("bcast_sent", record);
    }
    if (!delivered.empty()) {
        text += "\n" + std::to_string(delivered.size()) +
                " delivered copies can be deleted with the button "
                "below.";
        std::string err;
        if (tg_.sendMessageHtml(ctx.message.chat.id, text,
                                ui_texts::bcastCleanupKeyboard(), 0,
                                &err) < 0)
            reply(ctx, text);
    } else if (sent_id > 0) {
        tg_.sendMessageId(ctx.message.chat.id, text);
    } else {
        reply(ctx, text);
    }
}

void Dispatcher::onStopBroadcast(const CommandContext& ctx) {
    // TgMusicBot cancelBroadcastHandler: same flag the cancel
    // button sets; the fan-out loop stops at the next target.
    if (!bcast_running_.load()) {
        reply(ctx, "No broadcast in progress.");
        return;
    }
    bcast_cancel_.store(true);
    reply(ctx, "Broadcast stopped.");
}

void Dispatcher::onMaintenance(const CommandContext& ctx) {
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        auto reason = store_.get("maint_reason");
        replyHtml(ctx, ui_texts::fmt(
                           ui_texts::kMaintUsage,
                           {{"state", maintenanceOn() ? "ON" : "OFF"},
                            {"reason", reason && !reason->empty() ? *reason
                                                                  : "none"}}));
        return;
    }
    if (flagOff(args[0])) {
        if (!maintenanceOn()) {
            replyHtml(ctx, ui_texts::kMaintAlreadyOff);
            return;
        }
        store_.set("maintenance", "0");
        store_.set("maint_reason", "");
        replyHtml(ctx, ui_texts::kMaintDisabled);
    } else if (flagOn(args[0])) {
        if (maintenanceOn()) {
            replyHtml(ctx, ui_texts::kMaintAlreadyOn);
            return;
        }
        std::string reason;
        for (size_t i = 1; i < args.size(); ++i) {
            if (!reason.empty()) reason += " ";
            reason += args[i];
        }
        store_.set("maintenance", "1");
        store_.set("maint_reason", reason);
        replyHtml(ctx, ui_texts::maintEnabledText(
                           reason.empty() ? "none" : reason));
    } else {
        auto reason = store_.get("maint_reason");
        replyHtml(ctx, ui_texts::fmt(
                           ui_texts::kMaintUsage,
                           {{"state", maintenanceOn() ? "ON" : "OFF"},
                            {"reason", reason && !reason->empty() ? *reason
                                                                  : "none"}}));
    }
}

void Dispatcher::onAutoleave(const CommandContext& ctx) {
    auto args = splitArgs(ctx.args);
    auto on = store_.get("autoleave");
    if (args.empty() || (!flagOn(args[0]) && !flagOff(args[0]))) {
        reply(ctx, std::string("Autoleave is ") +
                       ((on && *on == "1") ? "ON" : "OFF") +
                       ". Usage: /autoleave on|off");
        return;
    }
    bool want = flagOn(args[0]);
    store_.set("autoleave", want ? "1" : "0");
    reply(ctx, std::string("Autoleave ") + (want ? "ON" : "OFF") +
                   ". (Enforced by the voice services: when a voice chat "
                   "empties, the assistant leaves.)");
}

void Dispatcher::onJson(const CommandContext& ctx) {
    const TgMessage& m = ctx.message;
    Json j = Json::objectOf({
        {"message_id", Json(m.message_id)},
        {"chat", Json::objectOf({
                     {"id", Json(m.chat.id)},
                     {"title", Json(m.chat.title)},
                     {"type", Json(m.chat.type)},
                 })},
        {"from", Json::objectOf({
                     {"id", Json(m.from.id)},
                     {"first_name", Json(m.from.first_name)},
                     {"username", Json(m.from.username)},
                     {"is_bot", Json(m.from.is_bot)},
                 })},
    });
    if (m.has_text) j.set("text", Json(m.text));
    if (m.has_reply_to) {
        j.set("reply_to_message_id", Json(m.reply_to_message_id));
        j.set("reply_from_id", Json(m.reply_from_id));
    }
    std::string out = j.dump();
    if (out.size() > 3500) out = out.substr(0, 3500) + "\n...";
    reply(ctx, out);
}

double Dispatcher::speedMbps(size_t bytes, double secs) {
    if (secs <= 0) return 0;
    return static_cast<double>(bytes) * 8.0 / (secs * 1e6);
}

std::string Dispatcher::formatSpeedtest(double down_mbps, bool up_ok,
                                        double up_mbps, int up_status,
                                        const std::string& up_error) {
    char b[64];
    std::snprintf(b, sizeof b, "%.2f", down_mbps);
    std::string out = std::string("Speed test:\nDownload: ") + b + " Mbps";
    if (!up_ok) {
        out += "\nUpload probe failed (HTTP " + std::to_string(up_status) +
               (up_error.empty() ? "" : ": " + up_error) + ").";
    } else {
        std::snprintf(b, sizeof b, "%.2f", up_mbps);
        out += std::string("\nUpload: ") + b + " Mbps";
    }
    return out;
}

void Dispatcher::onSpeedtest(const CommandContext& ctx) {
    // Real /speedtest (port group A item 4 — NoxBeats
    // bot_tools.cpp Cloudflare down/up/ping): the core has no HTTPS
    // client and must not spawn curl (FINAL-ARCHITECTURE.md
    // §1.2.3), so the probe runs in the backend as tools.speedtest
    // and this renders its measured numbers. A failed probe is
    // reported as failed — never invented figures.
    int64_t sent_id = reply(ctx, "Running speed test...");
    IpcResult r = ipc_.post("tools.speedtest",
                            Json::objectOf({{"chat_id", Json(ctx.message.chat.id)}}),
                            90);
    if (!r.ok) {
        std::string text = "Speed test failed: " + r.error_message;
        if (sent_id > 0) {
            std::string err;
            tg_.editMessageText(ctx.message.chat.id, sent_id, text,
                                InlineKeyboard{}, &err);
        } else {
            reply(ctx, text);
        }
        return;
    }
    double down = r.data.find("down_mbps") ? r.data.find("down_mbps")->asDouble() : 0;
    double up = r.data.find("up_mbps") ? r.data.find("up_mbps")->asDouble() : 0;
    bool up_ok = r.data.find("up_ok") && r.data.find("up_ok")->asBool();
    double ping = r.data.find("ping_ms") ? r.data.find("ping_ms")->asDouble() : 0;
    std::string text = formatSpeedtest(down, up_ok, up, 0, "");
    char b[64];
    std::snprintf(b, sizeof b, "%.2f", ping);
    text += std::string("\nPing: ") + b + " ms";
    if (sent_id > 0) {
        std::string err;
        tg_.editMessageText(ctx.message.chat.id, sent_id, text,
                            InlineKeyboard{}, &err);
    } else {
        reply(ctx, text);
    }
}

void Dispatcher::onBug(const CommandContext& ctx) {
    std::string text = trim(ctx.args);
    if (text.empty()) {
        reply(ctx, ui_texts::fmt(ui_texts::kBugUsage,
                                 {{"cmd", "/" + ctx.command}}));
        return;
    }
    if (text.size() > 1500) text.resize(1500);
    if (cfg_.logger_id == 0 && cfg_.owner_id == 0) {
        reply(ctx, "No log chat / owner is configured to receive bug "
                   "reports.");
        return;
    }
    int64_t dest = cfg_.logger_id ? cfg_.logger_id : cfg_.owner_id;
    std::string err;
    std::string report = ui_texts::fmt(
        ui_texts::kBugReport,
        {{"from", ui_texts::htmlEscape(displayName(ctx.message.from))},
         {"id", std::to_string(ctx.message.from.id)},
         {"where", std::to_string(ctx.message.chat.id)},
         {"text", ui_texts::htmlEscape(text)}});
    if (tg_.sendMessageHtml(dest, report, InlineKeyboard{}, 0, &err)) {
        reply(ctx, ui_texts::kBugThanks);
    } else {
        reply(ctx, ui_texts::kBugFailed);
    }
}

void Dispatcher::onPrivacy(const CommandContext& ctx) {
    replyHtml(ctx, ui_texts::kPrivacy);
}

void Dispatcher::onPing(const CommandContext& ctx) {
    auto t0 = std::chrono::steady_clock::now();
    int64_t up = static_cast<int64_t>(
        std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - boot_time_)
            .count());
    (void)t0;
    // /proc-based stats (NoxBeats tools.cpp: cpu_percent, mem_total_gb,
    // disk, rss_mb).
    double cpu = 0;
    {
        std::ifstream f("/proc/stat");
        std::string k;
        unsigned long long v[8] = {0};
        f >> k;
        for (auto& x : v) f >> x;
        unsigned long long idle = v[3] + v[4], total = 0;
        for (auto x : v) total += x;
        std::this_thread::sleep_for(std::chrono::milliseconds(200));
        std::ifstream f2("/proc/stat");
        f2 >> k;
        for (auto& x : v) f2 >> x;
        unsigned long long idle2 = v[3] + v[4], total2 = 0;
        for (auto x : v) total2 += x;
        double dt = static_cast<double>(total2 - total);
        if (dt > 0) cpu = (1.0 - static_cast<double>(idle2 - idle) / dt) * 100.0;
    }
    double mem_used_pct = 0, mem_total_gb = 0;
    {
        std::ifstream f("/proc/meminfo");
        std::string k, unit;
        double total = 0, avail = 0, v = 0;
        while (f >> k >> v >> unit) {
            if (k == "MemTotal:") total = v;
            if (k == "MemAvailable:") avail = v;
        }
        if (total > 0) {
            mem_total_gb = total / (1024.0 * 1024.0);
            mem_used_pct = (1.0 - avail / total) * 100.0;
        }
    }
    double disk_pct = 0;
    {
        struct statvfs s {};
        if (statvfs("/", &s) == 0) {
            double total = static_cast<double>(s.f_blocks) * s.f_frsize;
            double free = static_cast<double>(s.f_bfree) * s.f_frsize;
            if (total > 0) disk_pct = (total - free) / total * 100.0;
        }
    }
    double rss_mb = 0;
    {
        std::ifstream f("/proc/self/statm");
        long pages = 0, rss = 0;
        f >> pages >> rss;
        rss_mb = rss * static_cast<double>(sysconf(_SC_PAGESIZE)) /
                 (1024.0 * 1024.0);
    }
    char b[64];
    std::string up_str = std::to_string(up / 3600) + "h " +
                         std::to_string((up / 60) % 60) + "m " +
                         std::to_string(up % 60) + "s";
    // Real measured legs, never a fake 0ms:
    //  handler: message receipt -> here
    //  backend: IPC healthz roundtrip
    //  telegram: placeholder send -> edit roundtrip (below)
    auto fmt_ms = [](double ms) {
        char buf[64];
        if (ms < 1.0)
            std::snprintf(buf, sizeof buf, "<1ms (%.0f\u00b5s)", ms * 1000.0);
        else
            std::snprintf(buf, sizeof buf, "%.1fms", ms);
        return std::string(buf);
    };
    double handler_ms =
        static_cast<double>(telemetry::nowUs() - receiptUs(ctx)) / 1000.0;
    auto ipc_t0 = std::chrono::steady_clock::now();
    bool backend_ok = ipc_.healthz(5);
    double ipc_ms = std::chrono::duration<double, std::milli>(
                        std::chrono::steady_clock::now() - ipc_t0)
                        .count();
    std::string lat_str =
        "<b>Backend IPC:</b> <code>" +
        (backend_ok ? fmt_ms(ipc_ms) : std::string("unreachable")) +
        "</code>\n<b>Handler:</b> <code>" + fmt_ms(handler_ms) +
        "</code>";
    std::snprintf(b, sizeof b, "%.1f", cpu);
    std::string cpu_str = std::string(b) + "%";
    std::snprintf(b, sizeof b, "%.1f", mem_used_pct);
    std::string ram_str = std::string(b) + "% of ";
    std::snprintf(b, sizeof b, "%.1f", mem_total_gb);
    ram_str += std::string(b) + " GB (RSS ";
    std::snprintf(b, sizeof b, "%.1f", rss_mb);
    ram_str += std::string(b) + " MB)";
    std::snprintf(b, sizeof b, "%.1f", disk_pct);
    std::string disk_str = std::string(b) + "%";
    std::string card = ui_texts::pingCardText(
        bot_username_.empty() ? "Parlay" : "@" + bot_username_, lat_str,
        up_str, ram_str, cpu_str, disk_str, "");
    if (!cfg_.ping_img.empty()) {
        replyPhoto(ctx, cfg_.ping_img, card, InlineKeyboard{});
        return;
    }
    // Telegram leg: time the placeholder send, then edit it into
    // the final card carrying that measured roundtrip.
    auto send_t0 = std::chrono::steady_clock::now();
    int64_t msg_id = replyHtml(ctx, "<b>Pinging\u2026</b>");
    double tg_ms = std::chrono::duration<double, std::milli>(
                       std::chrono::steady_clock::now() - send_t0)
                       .count();
    if (msg_id <= 0) {
        replyHtml(ctx, card);
        return;
    }
    std::string final_card = ui_texts::pingCardText(
        bot_username_.empty() ? "Parlay" : "@" + bot_username_,
        "<b>Telegram:</b> <code>" + fmt_ms(tg_ms) + "</code>\n" + lat_str,
        up_str, ram_str, cpu_str, disk_str, "");
    std::string err;
    if (!tg_.editMessageText(ctx.message.chat.id, msg_id, final_card,
                             InlineKeyboard{}, &err))
        replyHtml(ctx, final_card);
}

void Dispatcher::onStreamStats(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    auto render = [this, chat]() {
        Json body = Json::objectOf({{"chat_id", Json(chat)}});
        CommandContext fake; fake.message.chat.id = chat;
        IpcResult r = vcCall(fake, "stream_stats", body);
        ui_texts::QualityInfo q; fetchQuality(chat, q);
        int64_t frames = 0; int64_t bytes=0; double bps=0; std::string state = "idle"; bool paused=false;
        if (r.ok) {
            if (auto* v=r.data.find("frames")) frames=v->asInt();
            if (auto* v=r.data.find("state")) state=v->asString();
            if (auto* v=r.data.find("paused")) paused=v->asBool();
            if (auto* v=r.data.find("pcm_bytes")) bytes=v->asInt();
            if (auto* v=r.data.find("pcm_bytes_per_sec")) bps=v->asDouble();
        }
        // Real measured values only: frames/bytes actually pushed
        // into ntgcalls (SendFrame success), rate measured between
        // samples. ntgcalls C API exposes no RTP packet counters,
        // so none are claimed. Configured Opus shown as set, no cap.
        return std::string("<b>Live Stream Stats</b>\n") +
          "VC: " + (callActive(chat)?"joined":"not joined") + " \u00b7 " + state + (paused?" \u00b7 paused":"") + "\n" +
          "Frames pushed to ntgcalls: " + std::to_string(frames) + "\n" +
          "Audio pushed: " + std::to_string(frames/100) + "s\n" +
          "PCM pushed: " + std::to_string(bytes) + " bytes\n" +
          "Measured PCM rate: " + std::to_string((int64_t)bps) + " B/s (" + std::to_string((int64_t)(bps*8/1000)) + " kbps)\n" +
          "Configured Opus: " + std::to_string(q.effective.bitrate_bps/1000) + " kbps\n" +
          "Frame: " + std::to_string(q.effective.frame_ms) + "ms \u00b7 Complexity " + std::to_string(q.effective.complexity) + "\n" +
          "<i>Updating every 3s. Playback continues.</i>";
    };
    InlineKeyboard kb = {{InlineButton::callback("Cancel", "pl:stats:cancel", ButtonStyle::Danger)}};
    int64_t id = replyKb(ctx, render(), kb);
    if (id <= 0) return;
    int64_t msg_chat = ctx.message.chat.id;
    workers_.launch([this, render, kb, msg_chat, id]() {
        for (int i=0;i<20;i++) {
            if (waitForShutdown(std::chrono::seconds(3))) return;
            { std::lock_guard<std::mutex> lk(stats_mu_);
              if (stats_cancelled_.erase(id)) return; }
            std::string err;
            if (!tg_.editMessageText(msg_chat, id, render(), kb, &err)) break;
        }
    });
}
void Dispatcher::onStats(const CommandContext& ctx) {
    int64_t up = static_cast<int64_t>(
        std::chrono::duration_cast<std::chrono::seconds>(
            std::chrono::steady_clock::now() - boot_time_)
            .count());
    std::string up_str = std::to_string(up / 3600) + "h " +
                         std::to_string((up / 60) % 60) + "m " +
                         std::to_string(up % 60) + "s";
    double mem_used_pct = 0, mem_total_gb = 0, disk_pct = 0, rss_mb = 0;
    {
        std::ifstream f("/proc/meminfo");
        std::string k, unit;
        double total = 0, avail = 0, v = 0;
        while (f >> k >> v >> unit) {
            if (k == "MemTotal:") total = v;
            if (k == "MemAvailable:") avail = v;
        }
        if (total > 0) {
            mem_total_gb = total / (1024.0 * 1024.0);
            mem_used_pct = (1.0 - avail / total) * 100.0;
        }
    }
    {
        struct statvfs s {};
        if (statvfs("/", &s) == 0) {
            double total = static_cast<double>(s.f_blocks) * s.f_frsize;
            double free = static_cast<double>(s.f_bfree) * s.f_frsize;
            if (total > 0) disk_pct = (total - free) / total * 100.0;
        }
    }
    {
        std::ifstream f("/proc/self/statm");
        long pages = 0, rss = 0;
        f >> pages >> rss;
        rss_mb = rss * static_cast<double>(sysconf(_SC_PAGESIZE)) /
                 (1024.0 * 1024.0);
    }
    double cpu = 0;
    {
        std::ifstream f("/proc/stat");
        std::string k;
        unsigned long long v[8] = {0};
        f >> k;
        for (auto& x : v) f >> x;
        unsigned long long idle = v[3] + v[4], total = 0;
        for (auto x : v) total += x;
        std::this_thread::sleep_for(std::chrono::milliseconds(200));
        std::ifstream f2("/proc/stat");
        f2 >> k;
        for (auto& x : v) f2 >> x;
        unsigned long long idle2 = v[3] + v[4], total2 = 0;
        for (auto x : v) total2 += x;
        double dt = static_cast<double>(total2 - total);
        if (dt > 0) cpu = (1.0 - static_cast<double>(idle2 - idle) / dt) * 100.0;
    }
    char b[32];
    std::snprintf(b, sizeof b, "%.1f", cpu);
    std::string system_block = "Uptime: " + up_str + "\nCPU: " + b + "%\nCores: " +
                               std::to_string(std::thread::hardware_concurrency());
    std::snprintf(b, sizeof b, "%.1f", mem_used_pct);
    std::string memory_block = "RAM: " + std::string(b) + "% of ";
    std::snprintf(b, sizeof b, "%.1f", mem_total_gb);
    memory_block += std::string(b) + " GB\nRSS: ";
    std::snprintf(b, sizeof b, "%.1f", rss_mb);
    memory_block += std::string(b) + " MB";
    std::snprintf(b, sizeof b, "%.1f", disk_pct);
    // (No "Store:" line: the core's only store is the JSON file —
    // see store.hpp. There is no database backend to report.)
    std::string server_block = "Disk: " + std::string(b) + "%";
    std::string bot_block =
        "Served chats: " + std::to_string(store_.smembers("chats").size()) +
        "\nServed users: " + std::to_string(store_.smembers("users").size()) +
        "\nSudoers: " +
        std::to_string(store_.smembers("sudoers").size() +
                       (cfg_.owner_id ? 1 : 0)) +
        "\nBlacklisted chats: " +
        std::to_string(store_.smembers("bl_chats").size()) +
        "\nBlacklisted users: " +
        std::to_string(store_.smembers("bl_users").size()) +
        "\nActive voice chats: " +
        std::to_string(store_.keys("call:").size()) +
        "\nCommands registered: " + std::to_string(routes_.size()) +
        " routes";
    std::string versions_block =
        "Build: C++20, MTProto (TDLib) + UDS backend\nBackend: " +
        (ipc_.healthz("") ? std::string("reachable")
                          : std::string("unreachable"));
    std::string classic = ui_texts::fmt(ui_texts::kStatsCard,
                                        {{"system", system_block},
                                         {"memory", memory_block},
                                         {"server", server_block},
                                         {"bot", bot_block},
                                         {"versions", versions_block},
                                         {"library", ""}});
    replyRich(ctx, rich_ui::chartCard(
                       "Bot Statistics",
                       {{"System", system_block},
                        {"Memory", memory_block},
                        {"Server", server_block},
                        {"Bot", bot_block},
                        {"Versions", versions_block}},
                       classic));
}

void Dispatcher::onMenu(const CommandContext& ctx) {
    // Admin-only remix panel (§2.3): the current track + next track
    // with the merged control keyboard. Panel presses are requester-
    // only (see cbPlayer).
    if (!canManageVc(ctx)) return;
    int64_t chat = vcTarget(ctx);
    Json np, track;
    std::string now_title, now_url, next_title, next_url;
    if (nowPlaying(chat, np, track)) {
        now_title = track.find("title") ? track.find("title")->asString() : "";
        now_url = track.find("url") ? track.find("url")->asString() : "";
        Json q;
        std::string qerr;
        // Waiting-only list (§1.7): the next track is items[0] —
        // the current track is not in the list.
        if (apiQueueList(chat, q, qerr) && q.size() > 0) {
            const Json* nt = q.asArray()[0].find("track");
            if (nt) {
                next_title =
                    nt->find("title") ? nt->find("title")->asString() : "";
                next_url =
                    nt->find("url") ? nt->find("url")->asString() : "";
            }
        }
    }
    int64_t msg = replyKb(ctx,
                          ui_texts::menuPanelText(now_title, now_url,
                                                  next_title, next_url),
                          ui_texts::menuPanelKeyboard(chat));
    if (msg > 0) {
        store_.set("panelmsg:" + std::to_string(chat), std::to_string(msg));
        store_.set("paneluser:" + std::to_string(chat),
                   std::to_string(ctx.message.from.id));
    }
}

void Dispatcher::onId(const CommandContext& ctx) {
    // daslui /id incl. thread id (TODO1-D).
    std::string text = ui_texts::idText(ctx.message.chat.id, 0);
    text += "\nYour ID: " + std::to_string(ctx.message.from.id);
    if (ctx.message.thread_id != 0)
        text += "\nThread ID: " + std::to_string(ctx.message.thread_id);
    replyHtml(ctx, text);
}

void Dispatcher::onKeyboard(const CommandContext& ctx) {
    std::string a = lowerStr(trim(ctx.args));
    if (a == "off" || a == "remove" || a == "hide") {
        replyReplyKb(ctx, "Keyboard removed.", ReplyKeyboard{}, true);
        return;
    }
    replyReplyKb(ctx, ui_texts::kKeyboardEnabled,
                 ui_texts::persistentKeyboard());
}

void Dispatcher::onAbout(const CommandContext& ctx) {
    // The channel handle comes from the updates URL when it is a
    // t.me link; otherwise the repo name stands in.
    std::string channel = "ParlayMusic";
    if (cfg_.updates_url.rfind("https://t.me/", 0) == 0)
        channel = cfg_.updates_url.substr(13);
    replyHtml(ctx, ui_texts::fmt(ui_texts::kAbout, {{"channel", channel}}));
}

void Dispatcher::onStatus(const CommandContext& ctx) {
    // Music163bot's /status counts cached songs; step 7 wires the
    // real library count (library.stats, Navidrome-bot /status
    // idea). Per-chat/per-user cache counts do not exist in the
    // backend index, so those stay honestly zero. Step 5 adds the
    // VC activity line (Parlay _cmd_status -> activity.status_text)
    // as a rich card in groups.
    std::string total = "0", chat_count = "0", user_count = "0";
    std::string providers_text;
    {
        // Real counts (item 12): library.stats with user/chat ids
        // returns file-id cache total/by-user/by-chat.
        IpcResult stats = ipc_.post(
            "library.stats",
            Json::objectOf({{"user_id", Json(ctx.message.from.id)},
                            {"chat_id", Json(ctx.message.chat.id)}}),
            10);
        if (stats.ok) {
            auto num = [&](const char* k) {
                const Json* n = stats.data.find(k);
                return std::to_string(n ? n->asInt() : 0);
            };
            total = num("file_id_songs");
            if (total == "0") total = num("cached_songs");
            chat_count = num("file_id_by_chat");
            user_count = num("file_id_by_user");
            // Real provider health (music-bot handlers.py /status):
            // per-source state from the resolver ladder history +
            // config checks. Absent = unknown, never "ok".
            if (const Json* provs = stats.data.find("providers");
                provs && provs->isArray() && provs->size() > 0) {
                providers_text = "\n\n<b>Providers</b>";
                for (const auto& pr : provs->asArray()) {
                    auto pf = [&](const char* k) {
                        const Json* v = pr.find(k);
                        return v ? v->asString() : std::string();
                    };
                    std::string state = pf("state");
                    std::string icon = state == "ok" ? "🟢"
                                       : state == "degraded" ? "🟡"
                                       : state == "unconfigured" ? "⚪"
                                       : state == "unreachable" ? "🔴"
                                                                : "⚪";
                    providers_text += "\n" + icon + " <b>" +
                                      ui_texts::htmlEscape(pf("source")) +
                                      "</b>: " +
                                      ui_texts::htmlEscape(state);
                    if (!pf("detail").empty())
                        providers_text +=
                            " — " + ui_texts::htmlEscape(pf("detail"));
                }
            } else {
                providers_text =
                    "\n\n<b>Providers</b>: unknown (backend did not "
                    "report health)";
            }
        } else {
            providers_text =
                "\n\n<b>Providers</b>: unknown (backend unreachable)";
        }
    }
    std::string classic = ui_texts::fmt(
        ui_texts::kStatusText,
        {{"total", total},
         {"chat", std::to_string(ctx.message.chat.id)},
         {"chatCount", chat_count},
         {"userID", std::to_string(ctx.message.from.id)},
         {"userCount", user_count}}) + providers_text;
    {
        // NetEase provider health (item 11): auth mode + cookie.
        IpcResult ne = ipc_.post("netease.login.status",
                                 Json::objectOf({}), 10);
        if (ne.ok) {
            std::string auth = ne.data.find("auth")
                                   ? ne.data.find("auth")->asString()
                                   : "";
            bool cookie_ok = ne.data.find("cookie_ok") &&
                             ne.data.find("cookie_ok")->asBool();
            std::string nick = ne.data.find("nickname")
                                   ? ne.data.find("nickname")->asString()
                                   : "";
            classic += "\nNetEase: " + ui_texts::htmlEscape(auth);
            if (!nick.empty())
                classic += " (" + ui_texts::htmlEscape(nick) + ")";
            classic += cookie_ok ? " — cookie OK"
                                 : " — cookie needs /nelogin";
        }
    }
    if (!isGroup(ctx) || assistant_id_ == 0) {
        replyHtml(ctx, classic);
        return;
    }
    IpcResult r = vcCall(ctx, "activity.get",
                         Json::objectOf({{"account_id", Json(assistant_id_)},
                                         {"chat_id", Json(ctx.message.chat.id)}}));
    if (!r.ok) {
        replyHtml(ctx, classic);
        return;
    }
    std::string status_text = "No activity recorded for this chat.";
    if (const Json* st = r.data.find("status_text"))
        status_text = st->asString();
    bool call_active = false;
    std::vector<std::pair<std::string, std::string>> rows;
    if (const Json* row = r.data.find("activity")) {
        auto field = [&](const char* key) {
            const Json* v = row->find(key);
            return v ? v->asString() : std::string();
        };
        call_active = field("call_state") == "active";
        rows.push_back({"Call", field("call_state")});
        rows.push_back({"Account", field("membership")});
        const Json* transport = row->find("transport");
        rows.push_back({"Transport", transport && transport->asBool()
                                         ? "connected"
                                         : "disconnected"});
        if (const Json* cid = row->find("call_id"); cid && cid->asInt() != 0)
            rows.push_back({"Call id", std::to_string(cid->asInt())});
    }
    replyRich(ctx, rich_ui::activityCard(call_active, status_text, rows,
                                         classic + "\n" +
                                             ui_texts::htmlEscape(status_text)));
}

void Dispatcher::onNow(const CommandContext& ctx) {
    Json np, track;
    if (!nowPlaying(vcTarget(ctx), np, track)) {
        replyHtml(ctx, ui_texts::kNowIdle);
        return;
    }
    std::string title =
        track.find("title") ? track.find("title")->asString() : "";
    std::string url = track.find("url") ? track.find("url")->asString() : "";
    auto req = store_.get("last_requester_name:" +
                          std::to_string(vcTarget(ctx)));
    auto req_id = store_.get("last_requester_id:" +
                             std::to_string(vcTarget(ctx)));
    std::string requester = req ? *req : "someone";
    std::string requester_url =
        req_id ? "tg://user?id=" + *req_id : url;
    replyHtml(ctx, ui_texts::nowText(ui_texts::htmlEscape(title), url,
                                     ui_texts::htmlEscape(requester),
                                     requester_url));
}

void Dispatcher::onRepo(const CommandContext& ctx) {
    std::string url = cfg_.source_url.empty()
                          ? "https://github.com/filewrap/ParlayMusic"
                          : cfg_.source_url;
    InlineKeyboard kb = {
        {InlineButton::link("Source Code", url)},
    };
    replyKb(ctx, "Source code: <a href=\"" + url + "\">Parlay</a>", kb);
}

void Dispatcher::onDownloadSettings(const CommandContext& ctx) {
    replyKb(ctx, ui_texts::kDlSettingsIndex,
            ui_texts::dlSettingsIndexKeyboard());
}

bool Dispatcher::syncDownloadPrefs(int64_t user_id,
                                   const std::string& format,
                                   bool use_youtube,
                                   const std::string& tpl,
                                   std::string& error) {
    Json body = Json::objectOf({
        {"user_id", Json(user_id)},
        {"format", Json(format)},
        {"use_youtube", Json(use_youtube)},
    });
    // An empty template means "backend default"; sending "" would
    // be refused (must contain {ext}), so omit it.
    if (!tpl.empty()) body.set("path_template", Json(tpl));
    IpcResult r = ipc_.post("download.prefs", body, 10);
    if (!r.ok) {
        error = r.error_message.empty()
                    ? "the settings backend is unreachable."
                    : r.error_message;
        return false;
    }
    return true;
}

namespace {
// Shared /cleanup + pl:cleanup rendering: rich table card with
// styled Preview / Clean now buttons (step 7).
rich_ui::RichCard cleanupCard(const Json& d, bool dry_run,
                              bool audioless = false) {
    auto num = [&](const char* k) {
        const Json* v = d.find(k);
        return std::to_string(v ? v->asInt() : 0);
    };
    std::string classic = "<b>Download Cleanup</b>\n";
    classic += dry_run ? "Preview only — nothing deleted.\n" : "";
    if (audioless) {
        // music-bot audioless release cleanup: folders with no
        // audio anywhere beneath them (sidecars only).
        classic += "Audioless folders removed: " + num("dirs_removed") +
                   "\nSidecar files: " + num("removed") + " (" +
                   num("bytes") + " bytes)\nKept: " + num("kept");
        if (const Json* dirs = d.find("dirs"); dirs && dirs->isArray()) {
            int shown = 0;
            for (const auto& dir : dirs->asArray()) {
                if (++shown > 10) {
                    classic += "\n… and " +
                               std::to_string(dirs->size() - 10) + " more";
                    break;
                }
                classic += "\n• " +
                           ui_texts::htmlEscape(dir.asString());
            }
        }
    } else {
        classic += "Removed: " + num("removed") + " files (" +
                   num("bytes") + " bytes)\nKept: " + num("kept") +
                   "\nIdle threshold: " + num("idle_hours") + " h";
    }
    rich_ui::RichCard card = rich_ui::chartCard(
        audioless ? (dry_run ? "Audioless Cleanup (preview)"
                             : "Audioless Cleanup")
                  : (dry_run ? "Download Cleanup (preview)"
                             : "Download Cleanup"),
        audioless
            ? std::vector<std::pair<std::string, std::string>>{
                  {"Folders removed", num("dirs_removed")},
                  {"Sidecar files", num("removed")},
                  {"Reclaimed", num("bytes") + " bytes"},
                  {"Kept", num("kept")}}
            : std::vector<std::pair<std::string, std::string>>{
                  {"Removed", num("removed") + " files"},
                  {"Reclaimed", num("bytes") + " bytes"},
                  {"Kept", num("kept") + " files"},
                  {"Idle threshold", num("idle_hours") + " h"}},
        classic);
    std::string prefix = audioless ? "pl:cleanup:audioless:" : "pl:cleanup:";
    card.keyboard = {{InlineButton::callback("Preview", prefix + "dry",
                                             ButtonStyle::Primary),
                      InlineButton::callback("Clean now", prefix + "run",
                                             ButtonStyle::Danger)}};
    return card;
}
}  // namespace

void Dispatcher::onCleanup(const CommandContext& ctx) {
    // /cleanup [preview] (sudo): reclaim idle orphan downloads.
    // /cleanup audioless [preview]: remove release folders holding
    // no audio (music-bot cleanup). Library-indexed files and
    // live-run folders are never touched either way.
    std::string args = lowerStr(trim(ctx.args));
    bool audioless = args.rfind("audioless", 0) == 0;
    bool dry = args.find("preview") != std::string::npos ||
               args.find("dry") != std::string::npos;
    Json body = Json::objectOf({{"dry_run", Json(dry)}});
    if (audioless) body.set("mode", Json("audioless"));
    IpcResult r = ipc_.post("download.cleanup", body, 60);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    replyRich(ctx, cleanupCard(r.data, dry, audioless));
}

void Dispatcher::cbCleanup(const TgCallbackQuery& cq,
                           const std::vector<std::string>& parts) {
    if (!isSudo(cq.from.id)) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    // pl:cleanup:dry|run (idle) | pl:cleanup:audioless:dry|run
    bool audioless = parts.size() >= 4 && parts[2] == "audioless";
    std::string verb = audioless ? parts[3]
                                 : (parts.size() >= 3 ? parts[2] : "");
    bool dry = verb == "dry";
    if (verb != "dry" && verb != "run") {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    Json body = Json::objectOf({{"dry_run", Json(dry)}});
    if (audioless) body.set("mode", Json("audioless"));
    IpcResult r = ipc_.post("download.cleanup", body, 60);
    if (!r.ok) {
        answerCb(cq, r.error_message, true);
        return;
    }
    answerCb(cq, dry ? "Preview updated." : "Cleanup done.");
    rich_ui::RichCard card = cleanupCard(r.data, dry, audioless);
    editCbCard(cq, card.classic_html, card.keyboard);
}

// --- ML companion (unification step 6) -----------------------------------
// Core talks only to backend-go ml.* actions; backend brokers to
// ml-python. ML down surfaces as a plain error card, never raw JSON.

namespace {
std::string mlStr(const Json& j, const char* key) {
    const Json* v = j.find(key);
    return v ? v->asString() : std::string();
}
}  // namespace

void Dispatcher::sendMlRecs(int64_t chat_id, int64_t reply_to,
                            const std::string& heading, const Json& data) {
    std::vector<rich_ui::MlRecItem> items;
    std::string classic = "<b>" + ui_texts::htmlEscape(heading) + "</b>";
    const Json* arr = data.find("items");
    if (arr) {
        for (const Json& raw : arr->asArray()) {
            const Json* track = raw.find("track");
            if (!track) continue;
            rich_ui::MlRecItem it;
            const Json* rank = raw.find("rank");
            it.rank = rank ? static_cast<int>(rank->asInt()) : 0;
            if (it.rank == 0) it.rank = static_cast<int>(items.size()) + 1;
            it.title = mlStr(*track, "title");
            it.artist = mlStr(*track, "artist");
            it.why = mlStr(raw, "why_text");
            it.token = mlStr(raw, "token");
            items.push_back(it);
            classic += "\n" + std::to_string(it.rank) + ". " +
                       ui_texts::htmlEscape(it.title);
            if (!it.artist.empty())
                classic += " — " + ui_texts::htmlEscape(it.artist);
            if (!it.why.empty())
                classic += "\n<i>" + ui_texts::htmlEscape(it.why) + "</i>";
        }
    }
    CommandContext fake;
    fake.message.chat.id = chat_id;
    fake.message.message_id = reply_to;
    if (items.empty()) {
        replyHtml(fake, "No recommendations yet — play a few songs "
                        "first so ML can learn your taste.");
        return;
    }
    replyRich(fake, rich_ui::mlRecsCard(heading, items, classic));
}

void Dispatcher::onMood(const CommandContext& ctx) {
    std::string mood = lowerStr(trim(ctx.args));
    Json body = Json::objectOf({
        {"user_id", Json(ctx.message.from.id)},
        {"chat_id", Json(ctx.message.chat.id)},
        {"top_k", Json(10)},
    });
    if (!mood.empty()) {
        Json::Object o = body.asObject();
        o["mood"] = Json(mood);
        body = Json(o);
    }
    IpcResult r = vcCall(ctx, "ml.recommend", body);
    if (!r.ok) {
        replyRich(ctx, rich_ui::errorCard(
                           "ML companion unavailable", r.error_message,
                           "Code: " + r.error_code,
                           "ML companion unavailable: " +
                               ui_texts::htmlEscape(r.error_message)));
        return;
    }
    sendMlRecs(ctx.message.chat.id, ctx.message.message_id,
               mood.empty() ? "For you" : "Mood: " + mood, r.data);
}

// Bare /never /anchor /why act on the now-playing track; an
// explicit argument is a canonical <source>:<id> track id.
bool Dispatcher::mlTargetTrack(const CommandContext& ctx,
                               std::string& track_id) {
    std::string arg = trim(ctx.args);
    if (!arg.empty()) {
        track_id = arg;
        return true;
    }
    Json np, track;
    if (!nowPlaying(ctx.message.chat.id, np, track)) return false;
    track_id = mlStr(track, "id");
    return !track_id.empty();
}

void Dispatcher::onNever(const CommandContext& ctx) {
    std::string track_id;
    if (!mlTargetTrack(ctx, track_id)) {
        replyHtml(ctx, "Usage: /never while a song plays, or "
                       "/never &lt;source:id&gt;.");
        return;
    }
    IpcResult r = vcCall(ctx, "ml.prefs",
                         Json::objectOf({
                             {"user_id", Json(ctx.message.from.id)},
                             {"action", Json("never")},
                             {"track_id", Json(track_id)},
                         }));
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    replyHtml(ctx, "Got it — never recommending <code>" +
                       ui_texts::htmlEscape(track_id) + "</code> again.");
}

void Dispatcher::onAnchor(const CommandContext& ctx) {
    std::string arg = lowerStr(trim(ctx.args));
    std::string track_id;
    if (arg == "clear" || arg == "off") {
        track_id = "";
    } else if (!mlTargetTrack(ctx, track_id)) {
        replyHtml(ctx, "Usage: /anchor while a song plays, "
                       "/anchor &lt;source:id&gt;, or /anchor clear.");
        return;
    }
    IpcResult r = vcCall(ctx, "ml.prefs",
                         Json::objectOf({
                             {"user_id", Json(ctx.message.from.id)},
                             {"action", Json("anchor")},
                             {"track_id", Json(track_id)},
                         }));
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    replyHtml(ctx, track_id.empty()
                       ? "Anchor cleared."
                       : "Anchor set to <code>" +
                             ui_texts::htmlEscape(track_id) +
                             "</code> — recs will orbit it.");
}

void Dispatcher::onAdventurous(const CommandContext& ctx) {
    std::string arg = trim(ctx.args);
    Json body = Json::objectOf({
        {"user_id", Json(ctx.message.from.id)},
        {"action", Json(arg.empty() ? "get" : "adventurous")},
        {"chat_id", Json(ctx.message.chat.id)},
    });
    if (!arg.empty()) {
        int level = -1;
        try {
            level = std::stoi(arg);
        } catch (...) {
        }
        if (level < 0 || level > 10) {
            replyHtml(ctx, "Usage: /adventurous 0-10 (0 = comfort zone, "
                           "10 = wild). Bare /adventurous shows prefs.");
            return;
        }
        Json::Object o = body.asObject();
        o["level"] = Json(level);
        body = Json(o);
    }
    IpcResult r = vcCall(ctx, "ml.prefs", body);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* adv = r.data.find("adventurous");
    const Json* anchor = r.data.find("anchor");
    const Json* push = r.data.find("push_opt_in");
    const Json* digest = r.data.find("digest_opt_in");
    std::string text = "Adventurous: <b>" +
                       std::to_string(adv ? adv->asInt() : 0) + "/10</b>";
    if (anchor && !anchor->asString().empty())
        text += "\nAnchor: <code>" +
                ui_texts::htmlEscape(anchor->asString()) + "</code>";
    text += std::string("\nRec pushes: ") +
            (push && push->asBool() ? "on" : "off") +
            " · Weekly digest: " +
            (digest && digest->asBool() ? "on" : "off");
    text += "\nToggle: /digest on|off";
    replyHtml(ctx, text);
}

void Dispatcher::onWhy(const CommandContext& ctx) {
    std::string track_id;
    if (!mlTargetTrack(ctx, track_id)) {
        replyHtml(ctx, "Usage: /why while a song plays, or "
                       "/why &lt;source:id&gt;.");
        return;
    }
    IpcResult r = vcCall(ctx, "ml.why",
                         Json::objectOf({
                             {"user_id", Json(ctx.message.from.id)},
                             {"track_id", Json(track_id)},
                         }));
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    std::string why = mlStr(r.data, "why_text");
    replyRich(ctx, rich_ui::companionCard(
                       "Why this pick", {why},
                       "<b>Why this pick</b>\n" +
                           ui_texts::htmlEscape(why)));
}

void Dispatcher::onDigest(const CommandContext& ctx) {
    std::string arg = lowerStr(trim(ctx.args));
    if (arg == "on" || arg == "off") {
        IpcResult r = vcCall(ctx, "ml.prefs",
                             Json::objectOf({
                                 {"user_id", Json(ctx.message.from.id)},
                                 {"action", Json("digest_opt_in")},
                                 {"enabled", Json(arg == "on")},
                                 {"chat_id", Json(ctx.message.chat.id)},
                             }));
        if (!r.ok) {
            replyError(ctx, r);
            return;
        }
        replyHtml(ctx, arg == "on"
                           ? "Weekly digest on — see you Sunday."
                           : "Weekly digest off.");
        return;
    }
    IpcResult r = vcCall(ctx, "ml.digest",
                         Json::objectOf({
                             {"user_id", Json(ctx.message.from.id)},
                         }));
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    std::string text = mlStr(r.data, "text");
    replyRich(ctx, rich_ui::companionCard(
                       "Your week in music", {text},
                       "<b>Your week in music</b>\n" +
                           ui_texts::htmlEscape(text)));
}

void Dispatcher::onJournal(const CommandContext& ctx) {
    IpcResult r = vcCall(ctx, "ml.journal",
                         Json::objectOf({
                             {"user_id", Json(ctx.message.from.id)},
                         }));
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    std::vector<std::string> lines;
    std::string classic = "<b>Listening journal</b>";
    const Json* days = r.data.find("days");
    if (days) {
        for (const Json& d : days->asArray()) {
            std::string line = mlStr(d, "day") + ": " +
                               std::to_string(d.find("plays")
                                                  ? d.find("plays")->asInt()
                                                  : 0) +
                               " plays, " +
                               std::to_string(d.find("likes")
                                                  ? d.find("likes")->asInt()
                                                  : 0) +
                               " likes";
            lines.push_back(line);
            classic += "\n" + ui_texts::htmlEscape(line);
        }
    }
    if (lines.empty()) lines.push_back("Nothing logged yet.");
    replyRich(ctx, rich_ui::companionCard("Listening journal", lines,
                                          classic));
}

void Dispatcher::onFeelLike(const CommandContext& ctx) {
    std::string query = trim(ctx.args);
    if (query.empty()) {
        replyHtml(ctx, "Usage: /feellike &lt;mood or song&gt; — "
                       "e.g. /feellike rainy 4am drive.");
        return;
    }
    IpcResult r = vcCall(ctx, "ml.feel_like",
                         Json::objectOf({
                             {"user_id", Json(ctx.message.from.id)},
                             {"chat_id", Json(ctx.message.chat.id)},
                             {"query", Json(query)},
                         }));
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    sendMlRecs(ctx.message.chat.id, ctx.message.message_id,
               "Feels like: " + query, r.data);
}

void Dispatcher::onListenTo(const CommandContext& ctx) {
    std::string query = trim(ctx.args);
    if (query.empty()) {
        replyHtml(ctx, "Usage: /listen &lt;song&gt; — ML listens and "
                       "reports what it hears.");
        return;
    }
    IpcResult r = vcCall(ctx, "ml.listen_to",
                         Json::objectOf({
                             {"user_id", Json(ctx.message.from.id)},
                             {"chat_id", Json(ctx.message.chat.id)},
                             {"query", Json(query)},
                         }));
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    replyHtml(ctx, "Listening to <b>" + ui_texts::htmlEscape(query) +
                       "</b>… result will land here.");
}

void Dispatcher::cbMl(const TgCallbackQuery& cq,
                      const std::vector<std::string>& parts) {
    // pl:ml:<play|plus|minus|why>:<token>
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    const std::string& token = parts[3];
    CommandContext ctx;
    ctx.message.chat.id = cq.chat_id;
    ctx.message.from = cq.from;
    ctx.command = "mood";
    if (verb == "plus" || verb == "minus") {
        IpcResult r = vcCall(ctx, "ml.feedback",
                             Json::objectOf({
                                 {"user_id", Json(cq.from.id)},
                                 {"chat_id", Json(cq.chat_id)},
                                 {"token", Json(token)},
                                 {"signal", Json(verb == "plus" ? 1 : -1)},
                                 {"event_id", Json("cb:" + cq.id)},
                                 {"source", Json("core")},
                             }));
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, verb == "plus" ? "More like this 👍"
                                    : "Less like this 👎");
        return;
    }
    if (verb == "why") {
        IpcResult r = vcCall(ctx, "ml.why",
                             Json::objectOf({
                                 {"user_id", Json(cq.from.id)},
                                 {"chat_id", Json(cq.chat_id)},
                                 {"token", Json(token)},
                             }));
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, mlStr(r.data, "why_text"), true);
        return;
    }
    if (verb == "play") {
        if (cq.chat_id > 0) {
            answerCb(cq, "Play this in a group voice chat.", true);
            return;
        }
        IpcResult resolved = vcCall(ctx, "ml.resolve",
                                    Json::objectOf({
                                        {"token", Json(token)},
                                        {"user_id", Json(cq.from.id)},
                                        {"chat_id", Json(cq.chat_id)},
                                    }));
        if (!resolved.ok) {
            answerCb(cq, "This pick expired — run /mood again.", true);
            return;
        }
        const Json* track = resolved.data.find("track");
        std::string query = track ? mlStr(*track, "url") : "";
        if (query.empty() && track)
            query = mlStr(*track, "title") + " " + mlStr(*track, "artist");
        IpcResult r = vcCall(ctx, "vc.play",
                             Json::objectOf({
                                 {"chat_id", Json(cq.chat_id)},
                                 {"query", Json(query)},
                                 {"requested_by", Json(cq.from.id)},
                             }));
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, "Playing 🎧");
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::onMlEvent(const std::string& event, const Json& data) {
    int64_t chat_id = data.find("chat_id") ? data.find("chat_id")->asInt() : 0;
    if (chat_id == 0 && data.find("user_id"))
        chat_id = data.find("user_id")->asInt();
    if (chat_id == 0) return;
    if (event == "RecReady") {
        std::string mood = mlStr(data, "mood");
        sendMlRecs(chat_id, 0,
                   mood.empty() ? "Fresh picks for you"
                                : "Mood: " + mood,
                   data);
        return;
    }
    if (event == "CompanionMessage") {
        std::string kind = mlStr(data, "kind");
        std::string text = mlStr(data, "text");
        std::string heading = kind == "digest" ? "Your week in music"
                              : kind == "heard" ? "Heard something"
                                                : "Companion";
        CommandContext fake;
        fake.message.chat.id = chat_id;
        replyRich(fake, rich_ui::companionCard(
                            heading, {text},
                            "<b>" + heading + "</b>\n" +
                                ui_texts::htmlEscape(text)));
        return;
    }
    if (event == "MlListenDone") {
        CommandContext fake;
        fake.message.chat.id = chat_id;
        const Json* ok = data.find("ok");
        if (ok && !ok->asBool()) {
            replyHtml(fake, "Couldn't listen: " +
                                ui_texts::htmlEscape(mlStr(data, "error")));
            return;
        }
        std::string caption = mlStr(data, "caption");
        if (caption.empty()) caption = "Listened — dossier updated.";
        replyRich(fake, rich_ui::companionCard(
                            "What I heard", {caption},
                            "<b>What I heard</b>\n" +
                                ui_texts::htmlEscape(caption)));
    }
}

void Dispatcher::onEval(const CommandContext& ctx) {
    // Owner-only remote shell (NoxBeats tools.cpp /eval). 60 s cap,
    // last 3000 chars of output.
    std::string cmd = trim(ctx.args);
    if (cmd.empty()) {
        reply(ctx, ui_texts::kEvalNoInput);
        return;
    }
    reply(ctx, "Running...");
    int code = 0;
    std::string out = runShell(cmd, 60, code);
    if (out.size() > 3000) out = "..." + out.substr(out.size() - 3000);
    if (out.empty()) out = "(no output)";
    std::string body =
        "<b>Input:</b>\n<code>" +
        ui_texts::htmlEscape(cmd.substr(0, 800)) + "</code>\n" +
        ui_texts::evalOutputText(ui_texts::htmlEscape(out)) + "\nExit: " +
        std::to_string(code);
    if (code != 0) body = std::string(ui_texts::kEvalError) + body;
    replyHtml(ctx, body);
}

void Dispatcher::onLogs(const CommandContext& ctx) {
    std::string out;
    bool file_missing = false;
    if (!cfg_.log_file.empty()) {
        std::ifstream f(cfg_.log_file);
        if (!f) {
            file_missing = true;
        } else {
            std::vector<std::string> lines;
            std::string l;
            while (std::getline(f, l)) {
                lines.push_back(l);
                if (lines.size() > 200) lines.erase(lines.begin());
            }
            for (size_t i = lines.size() > 40 ? lines.size() - 40 : 0;
                 i < lines.size(); ++i)
                out += lines[i] + "\n";
        }
    }
    if (out.empty()) {
        std::lock_guard<std::mutex> lk(log_mu_);
        if (recent_log_.empty()) {
            reply(ctx, file_missing ? ui_texts::kLogsMissing
                                    : ui_texts::kLogsNone);
            return;
        }
        out = "Recent commands (in-memory log):\n";
        for (const auto& line : recent_log_) out += line + "\n";
    }
    if (out.size() > 3500) out = out.substr(0, 3500) + "\n...";
    reply(ctx, out);
}

void Dispatcher::onLogger(const CommandContext& ctx) {
    auto args = splitArgs(ctx.args);
    auto on = store_.get("logger_on");
    bool enabled = !(on && *on == "0");
    if (args.empty() || (args[0] != "on" && args[0] != "off" &&
                        args[0] != "enable" && args[0] != "disable")) {
        reply(ctx, ui_texts::fmt(ui_texts::kLoggerUsage,
                                 {{"status", enabled ? "ON" : "OFF"}}));
        return;
    }
    bool want_on = args[0] == "on" || args[0] == "enable";
    if (want_on && cfg_.logger_id == 0) {
        reply(ctx, ui_texts::kLoggerNeedId);
        return;
    }
    store_.set("logger_on", want_on ? "1" : "0");
    reply(ctx, want_on ? ui_texts::kLoggerEnabled
                       : ui_texts::kLoggerDisabled);
}

void Dispatcher::onRestart(const CommandContext& ctx) {
    // A song playing in this chat gets the confirm card (§25);
    // otherwise restart at once.
    Json np, track;
    if (nowPlaying(vcTarget(ctx), np, track)) {
        replyKb(ctx, ui_texts::kRestartConfirm,
                ui_texts::restartConfirmKeyboard(vcTarget(ctx)));
        return;
    }
    reply(ctx, "Restarting... (exit 42; the supervisor should bring me "
               "back.)");
    std::cout << "[cmd] /restart requested by " << ctx.message.from.id
              << "; exiting 42\n";
    std::cout.flush();
    std::this_thread::sleep_for(std::chrono::milliseconds(200));
    std::exit(42);
}

// --- handlers: RTMP ------------------------------------------------------------
void Dispatcher::onSetRtmp(const CommandContext& ctx) {
    // RTMP targets carry a stream key: set them in a private chat only
    // (§20) — a key typed in a group is visible to every member.
    if (ctx.message.chat.type != "private") {
        reply(ctx, ui_texts::kRtmpDmOnly);
        return;
    }
    auto args = splitArgs(ctx.args);
    int64_t chat = ctx.message.chat.id;
    if (args.empty()) {
        std::string url = chatRtField(chat, "rtmp_url", "");
        reply(ctx, url.empty()
                       ? ui_texts::kRtmpNotSet
                       : "RTMP target is set (key hidden). Use /setrtmp "
                         "<url> <key> to replace it.");
        return;
    }
    if (args.size() == 1 && lowerStr(args[0]) == "off") {
        setChatRtField(chat, "rtmp_url", "");
        setChatRtField(chat, "rtmp_key", "");
        reply(ctx, ui_texts::kRtmpRemoved);
        return;
    }
    if (args.size() < 2) {
        reply(ctx, "Usage: /setrtmp <rtmp url> <stream key>");
        return;
    }
    if (args[0].rfind("rtmp://", 0) != 0 &&
        args[0].rfind("rtmps://", 0) != 0) {
        replyHtml(ctx, ui_texts::kRtmpInvalidUrl);
        return;
    }
    // The key is stored but never echoed back (NoxBeats rtmp.cpp scrub()).
    setChatRtField(chat, "rtmp_url", args[0]);
    setChatRtField(chat, "rtmp_key", args[1]);
    reply(ctx, ui_texts::kRtmpSaved);
}

void Dispatcher::onStream(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    int64_t chat = vcTarget(ctx);
    std::string url = chatRtField(chat, "rtmp_url", "");
    std::string key = chatRtField(chat, "rtmp_key", "");
    if (url.empty()) {
        reply(ctx, ui_texts::kRtmpNotSet);
        return;
    }
    std::string query = trim(ctx.args);
    if (query.empty()) {
        Json np, track;
        if (!nowPlaying(chat, np, track)) {
            replyHtml(ctx, ui_texts::kRtmpStreamUsage);
            return;
        }
        query = track.find("title") ? track.find("title")->asString() : "";
    }
    {
        std::lock_guard<std::mutex> lk(rtmp_mu_);
        if (rtmp_streams_.count(chat)) {
            reply(ctx, ui_texts::kRtmpAlreadyRunning);
            return;
        }
    }
    // Resolve the video to a file via the downloaders service.
    Json body = Json::objectOf({
        {"query", Json(query)},
        {"requested_by", Json(ctx.message.from.id)},
    });
    IpcResult r = ipc_.post("download/youtube", body, 120);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* path = r.data.find("file_path");
    if (!path || path->asString().empty()) {
        reply(ctx, "Downloader returned no file for that query.");
        return;
    }
    std::string target = url;
    if (!key.empty()) target += (target.back() == '/' ? "" : "/") + key;
    std::string log_path =
        (cfg_.data_dir.empty() ? "data" : cfg_.data_dir) + "/rtmp-" +
        std::to_string(chat) + ".log";
    pid_t pid = fork();
    if (pid == 0) {
        setsid();
        FILE* lf = freopen(log_path.c_str(), "w", stdout);
        if (lf) dup2(fileno(stdout), STDERR_FILENO);
        execlp("ffmpeg", "ffmpeg", "-re", "-i", path->asString().c_str(),
               "-c:v", "libx264", "-preset", "veryfast", "-c:a", "aac",
               "-f", "flv", target.c_str(), nullptr);
        _exit(127);
    }
    if (pid < 0) {
        reply(ctx, ui_texts::kRtmpStartFailed);
        return;
    }
    {
        std::lock_guard<std::mutex> lk(rtmp_mu_);
        rtmp_streams_[chat] = {pid, log_path,
                               std::chrono::steady_clock::now(), query};
    }
    replyHtml(ctx, ui_texts::rtmpStreamStartedText(
                       ui_texts::htmlEscape(query),
                       displayName(ctx.message.from)) +
                       "\n\n" + ui_texts::kRtmpDelayNote);
}

void Dispatcher::onStreamStop(const CommandContext& ctx) {
    if (!canManageVc(ctx)) return;
    int64_t chat = vcTarget(ctx);
    pid_t pid = 0;
    {
        std::lock_guard<std::mutex> lk(rtmp_mu_);
        auto it = rtmp_streams_.find(chat);
        if (it == rtmp_streams_.end()) {
            reply(ctx, ui_texts::kRtmpNone);
            return;
        }
        pid = it->second.pid;
        rtmp_streams_.erase(it);
    }
    if (pid > 0) {
        kill(-pid, SIGTERM);  // whole process group (setsid in onStream)
        int status = 0;
        waitpid(pid, &status, WNOHANG);
    }
    replyHtml(ctx, ui_texts::rtmpStoppedText(displayName(ctx.message.from)));
}

void Dispatcher::onStreamStatus(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    std::lock_guard<std::mutex> lk(rtmp_mu_);
    auto it = rtmp_streams_.find(chat);
    if (it == rtmp_streams_.end()) {
        reply(ctx, ui_texts::kRtmpNoneActive);
        return;
    }
    auto secs = std::chrono::duration_cast<std::chrono::seconds>(
                    std::chrono::steady_clock::now() - it->second.started)
                    .count();
    std::string tail;
    {
        std::ifstream f(it->second.log_path);
        std::vector<std::string> lines;
        std::string l;
        while (std::getline(f, l)) {
            if (!l.empty()) lines.push_back(l);
            if (lines.size() > 200) lines.erase(lines.begin());
        }
        for (size_t i = lines.size() > 5 ? lines.size() - 5 : 0;
             i < lines.size(); ++i)
            tail += lines[i] + "\n";
    }
    // Scrub the stream key out of the log tail before showing it.
    std::string key = chatRtField(chat, "rtmp_key", "");
    if (!key.empty()) {
        size_t p = 0;
        while ((p = tail.find(key, p)) != std::string::npos) {
            tail.replace(p, key.size(), "***");
            p += 3;
        }
    }
    replyHtml(ctx, ui_texts::rtmpStatusText(
                        ui_texts::htmlEscape(it->second.what),
                        ui_texts::mmss(secs)) +
                        " (ffmpeg pid " + std::to_string(it->second.pid) +
                        ").\n" + ui_texts::htmlEscape(tail));
}

// --- Step 5: Compass + membership/activity --------------------------------
// Ported from Parlay bot.py (companion /compass + feedback callbacks
// + hourly delivery), membership/ (watcher/notifier/audit) and
// activity.py (VC activity state). The backend broker
// (internal/compass) owns consent, callback tokens, the audit and
// activity buckets, and the ml-python connection; core is the only
// Telegram talker and every surface here is a rich card.

namespace {
// Membership classification (Parlay watcher user_added/user_joined
// vs user_left/user_kicked, in TDLib status terms).
bool statusInChat(const std::string& status) {
    return status == "creator" || status == "administrator" ||
           status == "member" || status == "restricted";
}
}  // namespace

void Dispatcher::setAssistantId(int64_t id) {
    assistant_id_ = id;
    assistant_account_ids_[0] = id;
    if (id == 0) return;
    // Connected transport never survives a restart (Parlay
    // ActivityTracker.start clears transport for the account).
    CommandContext fake;
    vcCall(fake, "activity.reset",
           Json::objectOf({{"account_id", Json(id)}}));
}

rich_ui::RichCard Dispatcher::compassCardFromItems(const std::string& title,
                                                  const Json& items) {
    std::vector<rich_ui::CompassItem> parsed;
    std::string classic = "<b>" + ui_texts::htmlEscape(title) + "</b>";
    if (items.isArray()) {
        int n = 0;
        for (const auto& item : items.asArray()) {
            rich_ui::CompassItem ci;
            if (const Json* v = item.find("title")) ci.title = v->asString();
            if (const Json* v = item.find("artist")) ci.artist = v->asString();
            if (const Json* v = item.find("duration")) ci.duration = v->asString();
            if (const Json* v = item.find("reason")) ci.reason = v->asString();
            if (const Json* v = item.find("source_url"))
                ci.source_url = v->asString();
            if (const Json* v = item.find("plus_token"))
                if (!v->asString().empty())
                    ci.plus_callback = "pl:compass:fb:" + v->asString();
            if (const Json* v = item.find("minus_token"))
                if (!v->asString().empty())
                    ci.minus_callback = "pl:compass:fb:" + v->asString();
            classic += "\n" + std::to_string(++n) + ". " +
                       ui_texts::htmlEscape(ci.title);
            parsed.push_back(std::move(ci));
        }
    }
    return rich_ui::compassCard(title, parsed, classic);
}

void Dispatcher::onCompass(const CommandContext& ctx) {
    // Parlay bot._command_compass, verbatim semantics and messages.
    const std::string usage =
        "Usage: /compass on|off|reset|delete|count [1-10]|suggestions";
    auto parts = splitArgs(lowerStr(trim(ctx.args)));
    int64_t uid = ctx.message.from.id;
    if (parts.empty()) {
        // Usage plus the caller's current state (status is additive;
        // the usage line itself is Parlay's).
        CommandContext fake = ctx;
        IpcResult r = vcCall(fake, "compass.status",
                             Json::objectOf({{"user_id", Json(uid)}}));
        std::vector<std::pair<std::string, std::string>> rows;
        if (r.ok) {
            if (const Json* pref = r.data.find("preference");
                pref && !pref->isNull()) {
                auto flag = [](const Json* v) {
                    return v && v->asBool() ? "yes" : "no";
                };
                rows.push_back({"Enabled", flag(pref->find("enabled"))});
                if (const Json* c = pref->find("recommendation_count"))
                    rows.push_back({"Picks per delivery",
                                    std::to_string(c->asInt())});
                rows.push_back({"Paused", flag(pref->find("paused"))});
            } else {
                rows.push_back({"Enabled", "no (never turned on)"});
            }
            if (const Json* mv = r.data.find("model_version"))
                rows.push_back({"Model", mv->asString()});
        }
        replyRich(ctx, rich_ui::settingsCard("Compass", rows, usage,
                                             InlineKeyboard{},
                                             ui_texts::htmlEscape(usage)));
        return;
    }
    const std::string& command = parts[0];
    auto prefs_call = [&](const Json& body, const std::string& done) {
        IpcResult r = vcCall(ctx, "compass.prefs", body);
        if (!r.ok) {
            // Broker bad_request messages are the user-facing
            // Parlay strings (private-chat / consent / count).
            if (r.error_code == "bad_request")
                reply(ctx, r.error_message);
            else
                replyError(ctx, r);
            return;
        }
        replyRich(ctx, rich_ui::settingsCard(
                           "Compass", {{"State", done}}, "",
                           InlineKeyboard{}, ui_texts::htmlEscape(done)));
    };
    if ((command == "on" || command == "off") && parts.size() == 1) {
        prefs_call(Json::objectOf({{"user_id", Json(uid)},
                                   {"op", Json(command)},
                                   {"is_private", Json(isPrivate(ctx))}}),
                   "Compass is " + command + ".");
    } else if (command == "count" && parts.size() == 2 &&
               parts[1].find_first_not_of("0123456789") ==
                   std::string::npos) {
        int count = std::stoi(parts[1]);
        if (count < 1 || count > 10) {
            reply(ctx, "Compass count must be from 1 to 10.");
            return;
        }
        prefs_call(Json::objectOf({{"user_id", Json(uid)},
                                   {"op", Json("count")},
                                   {"count", Json(count)}}),
                   "Compass will send " + std::to_string(count) +
                       " recommendation(s).");
    } else if (command == "reset" && parts.size() == 1) {
        IpcResult r = vcCall(ctx, "compass.reset",
                             Json::objectOf({{"user_id", Json(uid)}}));
        if (!r.ok) replyError(ctx, r);
        else reply(ctx, "Compass history controls were reset.");
    } else if (command == "delete" && parts.size() == 1) {
        IpcResult r = vcCall(ctx, "compass.delete",
                             Json::objectOf({{"user_id", Json(uid)}}));
        if (!r.ok) replyError(ctx, r);
        else reply(ctx, "Compass data was deleted.");
    } else if (command == "suggestions" && parts.size() == 1) {
        IpcResult r = vcCall(ctx, "compass.suggestions",
                             Json::objectOf({{"user_id", Json(uid)}}));
        if (!r.ok) {
            replyError(ctx, r);
            return;
        }
        const Json* items = r.data.find("items");
        if (!items || !items->isArray() || items->size() == 0) {
            reply(ctx, "No Compass suggestions are available.");
            return;
        }
        replyRich(ctx, compassCardFromItems("Compass suggestions", *items));
    } else {
        reply(ctx, usage);
    }
}

void Dispatcher::cbCompass(const TgCallbackQuery& cq,
                           const std::vector<std::string>& parts) {
    // pl:compass:fb:<token> — Parlay bot._feedback: owner-bound,
    // idempotent, "Feedback saved." either way once accepted.
    if (parts.size() != 4 || parts[2] != "fb" || parts[3].empty()) {
        answerCb(cq, "This action expired.", true);
        return;
    }
    CommandContext fake;
    fake.message.chat.id = cq.chat_id;
    fake.message.from = cq.from;
    IpcResult r = vcCall(fake, "compass.feedback",
                         Json::objectOf({{"user_id", Json(cq.from.id)},
                                         {"token", Json(parts[3])}}));
    if (!r.ok) {
        answerCb(cq, r.error_message.empty() ? "Feedback could not be saved."
                                             : r.error_message,
                 true);
        return;
    }
    answerCb(cq, "Feedback saved.");
}

void Dispatcher::onCompassDelivery(const Json& data) {
    // Hourly picks delivery (user order 2026-12-13): DM is the
    // correct primary. If DM cannot be sent (user never started
    // the bot), tag the user in the group where they last played
    // (broker passes it as chat_id) with the small reason.
    const Json* uid = data.find("user_id");
    const Json* cid = data.find("chat_id");
    const Json* did = data.find("delivery_id");
    const Json* items = data.find("items");
    int64_t user_id = uid ? uid->asInt() : 0;
    int64_t chat_id = cid ? cid->asInt() : 0;
    std::string delivery_id = did ? did->asString() : "";
    if (user_id == 0 || delivery_id.empty() || !items) return;
    std::string title = "Your hourly Compass picks";
    if (const Json* t = data.find("title"))
        if (!t->asString().empty()) title = t->asString();
    rich_ui::RichCard card = compassCardFromItems(title, *items);
    std::string err;
    int64_t sent = card.ok
        ? tg_.sendRichMessage(user_id, card.message, card.keyboard, 0,
                              &err, card.classic_html)
        : tg_.sendMessageHtml(user_id, card.classic_html,
                              card.keyboard, 0, &err);
    bool ok = sent > 0;
    if (!ok) {
        std::cerr << "[compass] DM delivery to " << user_id
                  << " failed: " << err << "\n";
        // Never tag the recipient in an inferred or unrelated group.
        int64_t group = chat_id;
        if (group < 0) {
            std::string tag =
                "<a href=\"tg://user?id=" + std::to_string(user_id) +
                "\">Hey</a>, start the bot in DM so hourly picks "
                "by your taste can reach you.";
            std::string terr;
            tg_.sendMessageHtml(group, tag, {}, 0, &terr);
        }
    }
    CommandContext fake;
    vcCall(fake, "compass.delivery_result",
           Json::objectOf({{"delivery_id", Json(delivery_id)},
                           {"user_id", Json(user_id)},
                           {"ok", Json(ok)},
                           {"blocked", Json(!ok)}}));
}

void Dispatcher::handleInlineCompass(const TgInlineQuery& iq) {
    // Inline "compass": the caller's suggestions as articles, each
    // with styled +/- callback buttons (owner-bound tokens). This
    // is the Compass inline surface; Parlay's inline "room" query
    // belongs to the listen-rooms step.
    CommandContext fake;
    fake.message.from = iq.from;
    IpcResult r = vcCall(fake, "compass.suggestions",
                         Json::objectOf({{"user_id", Json(iq.from.id)}}));
    std::string err;
    const Json* items = r.ok ? r.data.find("items") : nullptr;
    if (!items || !items->isArray() || items->size() == 0) {
        Json results = Json(Json::Array{inlineArticleResult(
            "compass-none", "No Compass suggestions",
            "Turn Compass on with /compass on in the bot DM",
            "No Compass suggestions are available.", "")});
        tg_.answerInlineQueryEx(iq.id, results, 0, true, "", "", &err);
        return;
    }
    Json::Array out;
    int n = 0;
    for (const auto& item : items->asArray()) {
        ++n;
        std::string title =
            item.find("title") ? item.find("title")->asString() : "Untitled";
        std::string reason =
            item.find("reason") ? item.find("reason")->asString() : "";
        std::string url = item.find("source_url")
                              ? item.find("source_url")->asString()
                              : "";
        std::string msg = title + (url.empty() ? "" : "\n" + url);
        Json result = inlineArticleResult(
            "compass-" + std::to_string(n), title, reason, msg, "");
        Json::Array row;
        auto button = [&](const char* label, const char* field) {
            const Json* tok = item.find(field);
            if (tok && !tok->asString().empty())
                row.push_back(Json::objectOf(
                    {{"text", Json(label)},
                     {"callback_data",
                      Json("pl:compass:fb:" + tok->asString())}}));
        };
        button(("- " + std::to_string(n)).c_str(), "minus_token");
        button(("+ " + std::to_string(n)).c_str(), "plus_token");
        if (!row.empty())
            result.set("reply_markup",
                       Json::objectOf({{"inline_keyboard",
                                        Json(Json::Array{Json(row)})}}));
        out.push_back(result);
    }
    tg_.answerInlineQueryEx(iq.id, Json(out), 0, true, "", "", &err);
}

bool Dispatcher::handleMembershipUpdate(const TgChatMemberUpdate& upd,
                                        int64_t account_id) {
    bool was_in = statusInChat(upd.old_status);
    bool now_in = statusInChat(upd.new_status);
    if (was_in == now_in) return false;  // promotion/demotion etc.
    std::string action = now_in ? "added" : "removed";
    CommandContext fake;
    fake.message.chat.id = upd.chat_id;
    Json body = Json::objectOf({
        {"account_id", Json(account_id)},
        {"action", Json(action)},
        {"chat_id", Json(upd.chat_id)},
        {"chat_title", Json(upd.chat_title)},
    });
    if (now_in && upd.actor_user_id != 0) {
        body.set("adder_id", Json(upd.actor_user_id));
        body.set("adder_name", Json(upd.actor_name));
    }
    IpcResult r = vcCall(fake, "membership.event", body);
    if (!r.ok) {
        std::cerr << "[membership] audit append failed for chat "
                  << upd.chat_id << ": " << r.error_message << "\n";
        return false;
    }
    if (account_id != 0 && account_id == assistant_id_) {
        // Owner notice through core (Parlay MembershipNotifier):
        // private rich card, never into the triggering chat.
        if (cfg_.owner_id != 0) {
            std::string chat_disp =
                upd.chat_title.empty()
                    ? "chat " + std::to_string(upd.chat_id)
                    : upd.chat_title + " (" + std::to_string(upd.chat_id) +
                          ")";
            std::string classic;
            if (now_in && upd.actor_user_id != 0) {
                std::string who =
                    upd.actor_name.empty()
                        ? "user " + std::to_string(upd.actor_user_id)
                        : upd.actor_name + " (" +
                              std::to_string(upd.actor_user_id) + ")";
                classic = "Your account was added to " +
                          ui_texts::htmlEscape(chat_disp) + " by " +
                          ui_texts::htmlEscape(who) + ".";
            } else if (now_in) {
                classic = "Your account was added to " +
                          ui_texts::htmlEscape(chat_disp) +
                          ", but the adder could not be determined.";
            } else {
                classic = "Your account left or was removed from " +
                          ui_texts::htmlEscape(chat_disp) + ".";
            }
            rich_ui::RichCard card = rich_ui::membershipCard(
                action, upd.chat_title, upd.chat_id, upd.actor_name,
                now_in ? upd.actor_user_id : 0, classic);
            std::string err;
            int64_t sent =
                card.ok ? tg_.sendRichMessage(cfg_.owner_id, card.message,
                                              card.keyboard, 0, &err,
                                              card.classic_html)
                        : tg_.sendMessageHtml(cfg_.owner_id, classic,
                                              InlineKeyboard{}, 0, &err);
            if (sent < 0)
                std::cerr << "[membership] owner notify failed: " << err
                          << "\n";
        }
        if (!now_in) {
            // Parlay activity membership_removed.
            vcCall(fake, "activity.update",
                   Json::objectOf(
                       {{"account_id", Json(account_id)},
                        {"chat_id", Json(upd.chat_id)},
                        {"membership", Json("left")},
                        {"transport", Json(false)},
                        {"unavailable_reason", Json("membership_removed")}}));
        }
    }
    return true;
}

namespace {
// Find the chat tracking a group call via activity.list (Parlay
// _find_by_call). 0 when unknown.
int64_t chatForCall(Dispatcher& self, int64_t account_id, int64_t call_id,
                    const std::function<IpcResult(const std::string&,
                                                  const Json&)>& call) {
    (void)self;
    if (call_id == 0) return 0;
    IpcResult r = call("activity.list",
                       Json::objectOf({{"account_id", Json(account_id)}}));
    if (!r.ok) return 0;
    const Json* rows = r.data.find("activity");
    if (!rows || !rows->isArray()) return 0;
    for (const auto& row : rows->asArray()) {
        const Json* cid = row.find("call_id");
        const Json* chat = row.find("chat_id");
        if (cid && chat && cid->asInt() == call_id) return chat->asInt();
    }
    return 0;
}
}  // namespace

void Dispatcher::handleGroupCallUpdate(const TgGroupCallUpdate& upd) {
    if (assistant_id_ == 0) return;
    CommandContext fake;
    auto call = [&](const std::string& action, const Json& body) {
        return vcCall(fake, action, body);
    };
    int64_t chat_id = upd.chat_id;
    if (chat_id == 0)
        chat_id = chatForCall(*this, assistant_id_, upd.group_call_id, call);
    if (chat_id == 0) return;  // discovery names the chat later
    fake.message.chat.id = chat_id;
    // Previous state decides call_discarded (Parlay: only when the
    // call was active before).
    bool was_active = false;
    IpcResult prev = vcCall(fake, "activity.get",
                            Json::objectOf({{"account_id", Json(assistant_id_)},
                                            {"chat_id", Json(chat_id)}}));
    if (prev.ok) {
        if (const Json* row = prev.data.find("activity"))
            if (const Json* st = row->find("call_state"))
                was_active = st->asString() == "active";
    }
    Json body = Json::objectOf({
        {"account_id", Json(assistant_id_)},
        {"chat_id", Json(chat_id)},
        {"call_id", Json(upd.group_call_id)},
        {"call_state", Json(upd.is_active ? "active" : "inactive")},
    });
    if (!upd.is_active) {
        body.set("membership", Json("left"));
        body.set("transport", Json(false));
        if (was_active)
            body.set("unavailable_reason", Json("call_discarded"));
    } else if (upd.joined_known) {
        body.set("membership", Json(upd.is_joined ? "joined" : "left"));
        if (upd.is_joined) body.set("unavailable_reason", Json(""));
    }
    vcCall(fake, "activity.update", body);
    // Empty VC rule: do not leave instantly. Leave at song end,
    // or 2-minute deadline if song longer. Clear state/card.
    // The maps are shared with the detached leave thread:
    // every access holds vc_empty_mu_ (the thread used to race
    // the update handler, and operator[] could insert).
    bool arm_empty = false;
    int64_t now = 0;
    {
        std::lock_guard<std::mutex> lk(vc_empty_mu_);
        if (upd.participant_count > 0)
            vc_participant_count_[chat_id] = upd.participant_count;
        if (upd.participant_count > 1) vc_empty_since_.erase(chat_id);
        if (upd.is_active && upd.is_joined &&
            upd.participant_count == 1 &&
            !vc_empty_since_.count(chat_id)) {
            now = std::chrono::duration_cast<std::chrono::seconds>(
                      std::chrono::system_clock::now().time_since_epoch())
                      .count();
            vc_empty_since_[chat_id] = now;
            arm_empty = true;
        }
    }
    if (arm_empty) {
        Json np, track;
        int64_t wait_sec = 120;
        if (nowPlaying(chat_id, np, track)) {
            int64_t dur = track.find("duration_sec") ? track.find("duration_sec")->asInt() : 0;
            int64_t pos = np.find("position_sec") ? np.find("position_sec")->asInt() : 0;
            if (dur > pos) wait_sec = std::min<int64_t>(120, dur - pos);
        }
        workers_.launch([this, chat_id, now, wait_sec]() {
            if (waitForShutdown(std::chrono::seconds(wait_sec))) return;
            {
                std::lock_guard<std::mutex> lk(vc_empty_mu_);
                auto it = vc_empty_since_.find(chat_id);
                if (it == vc_empty_since_.end() || it->second != now)
                    return;
                auto pc = vc_participant_count_.find(chat_id);
                if (pc != vc_participant_count_.end() && pc->second > 1)
                    return;
                vc_empty_since_.erase(it);
            }
            CommandContext ctx; ctx.message.chat.id = chat_id;
            vcCall(ctx, "stop", Json::objectOf({{"chat_id", Json(chat_id)}}));
            setCallActive(chat_id, false);
            int64_t cid = 0; bool ph = false;
            if (cardInfo(chat_id, cid, ph)) tg_.deleteMessage(chat_id, cid);
        });
    }
}

void Dispatcher::handleGroupCallParticipant(
    const TgGroupCallParticipantUpdate& upd) {
    if (assistant_id_ == 0 || !upd.is_current_user) return;
    CommandContext fake;
    auto call = [&](const std::string& action, const Json& body) {
        return vcCall(fake, action, body);
    };
    int64_t chat_id =
        chatForCall(*this, assistant_id_, upd.group_call_id, call);
    if (chat_id == 0) return;
    fake.message.chat.id = chat_id;
    // Parlay _apply_self: muted and cannot self-unmute = media
    // revoked (one-shot notify via the broker's reason change).
    bool media_revoked =
        upd.is_muted_for_all_users && !upd.can_unmute_self;
    vcCall(fake, "activity.update",
           Json::objectOf(
               {{"account_id", Json(assistant_id_)},
                {"chat_id", Json(chat_id)},
                {"membership", Json("joined")},
                {"unavailable_reason",
                 Json(media_revoked ? "media_revoked" : "")}}));
}

// --- Phase 9: callback router (UI_INVENTORY.md §1) -------------------------
// One namespace, colon-separated, 64-byte hard limit:
//   pl:<domain>:<verb>[:<arg>…]
// Unknown callbacks get the hand toast, never a crash. Player/queue
// buttons are admin-or-requester gated (§28.2): sudo, chat admin, auth
// user, or admin_mode==2. Search buttons are requester-only. The remix
// /menu panel is the exception: other users' taps are silently ignored.
void Dispatcher::handleCallback(const TgCallbackQuery& cq) {
    // Unknown callbacks are answered with the hand toast by direct
    // user order (2026-11-05, see phase10/PHASE10.md): the query is
    // still answered, with the text "🖐️" and alert off, so the
    // spinner ends. This covers only the router-level unknowns
    // below (empty / over-64-byte / non-pl: data, unknown domain).
    // A known domain keeps its own honest alerts for a malformed
    // verb or bad arguments (e.g. unknown help topic, out-of-range
    // quality value), and a handler that throws still answers with
    // the "not available yet" alert.
    if (cq.data.empty() || cq.data.size() > 64) {
        answerCb(cq, "🖐️", false);
        return;
    }
    if (callbackRateLimited(cq)) return;  // TODO1-D
    // Parlay companion callbacks: opaque owner-bound p:<token>.
    if (cq.data.rfind("p:", 0) == 0 && cq.data.size() > 2) {
        if (cq.chat_id < 0) noteLastChat(cq.from.id, cq.chat_id);
        cbListenRoom(cq, cq.data.substr(2));
        return;
    }
    std::vector<std::string> parts = splitCb(cq.data);
    if (parts.size() < 2 || parts[0] != "pl") {
        answerCb(cq, "🖐️", false);
        return;
    }
    // A button press proves the user is looking at this chat — same
    // last_chat signal as a group message (§13). Group ids are
    // negative; inline-mode buttons carry no message (chat_id 0).
    if (cq.chat_id < 0) noteLastChat(cq.from.id, cq.chat_id);
    const std::string& domain = parts[1];
    // Answer-first (queue-port Tier 3, item 21 — NoxBeats
    // play_cb.cpp): resolve the tapper's spinner BEFORE any work
    // runs, so a slow backend round-trip never leaves the button
    // loading. The answer is empty (no toast); the handler's
    // outcome toast below is the second answer on the same query —
    // the dl:go path already answers twice today. Unknown domains
    // keep their single "🖐️" answer (see the router-level unknowns
    // above), so the first answer fires for known domains only.
    static const char* kKnownDomains[] = {
        "help", "start", "close", "player", "queue", "set", "lang",
        "dl", "bcast", "auth", "search", "vote", "share", "del",
        "lossy", "restart", "dlset", "spotify", "play", "compass",
        "live", "ml", "cleanup", "noop", "lib", "up", "ne", "stats",
    };
    for (const char* d : kKnownDomains) {
        if (domain == d) {
            answerCb(cq, "");
            break;
        }
    }
    try {
        if (domain == "help") cbHelp(cq, parts);
        else if (domain == "start") cbStart(cq);
        else if (domain == "close") cbClose(cq);
        else if (domain == "player") cbPlayer(cq, parts);
        else if (domain == "play") cbPlay(cq, parts);
        else if (domain == "queue") cbQueue(cq, parts);
        else if (domain == "set") cbSet(cq, parts);
        else if (domain == "lang") cbLang(cq, parts);
        else if (domain == "dl") cbDl(cq, parts);
        else if (domain == "bcast") cbBcast(cq);
        else if (domain == "auth") cbAuth(cq, parts);
        else if (domain == "search") cbSearch(cq, parts);
        else if (domain == "vote") cbVote(cq, parts);
        else if (domain == "share") cbShare(cq, parts);
        else if (domain == "del") cbDel(cq, parts);
        else if (domain == "lossy") cbLossy(cq, parts);
        else if (domain == "restart") cbRestart(cq, parts);
        else if (domain == "dlset") cbDlset(cq, parts);
        else if (domain == "spotify") cbSpotify(cq, parts);
        else if (domain == "compass") cbCompass(cq, parts);
        else if (domain == "live") cbLive(cq, parts);
        else if (domain == "ml") cbMl(cq, parts);
        else if (domain == "cleanup") cbCleanup(cq, parts);
        else if (domain == "lib") cbLib(cq, parts);
        else if (domain == "up") cbUpload(cq, parts);
        else if (domain == "ne") cbNelogin(cq, parts);
        else if (domain == "stats") {
            { std::lock_guard<std::mutex> lk(stats_mu_);
              stats_cancelled_.insert(cq.message_id); }
            std::string err;
            tg_.editMessageText(cq.chat_id, cq.message_id,
                "<b>Live Stream Stats</b>\n<i>Cancelled.</i>",
                InlineKeyboard{}, &err);
            answerCb(cq, "Cancelled");
        }
        else if (domain == "noop") answerCb(cq, "");  // badge chip
        else
            answerCb(cq, "🖐️", false);  // unknown domain: hand toast (see above)
    } catch (const std::exception& e) {
        std::cerr << "[cb] handler for " << cq.data
                  << " threw: " << e.what() << "\n";
        answerCb(cq, ui_texts::kToastFeatureUnavailable, true);
    }
}

void Dispatcher::handleMyChatMember(const TgChatMemberUpdate& upd) {
    // Demotion goodbye (§2): the bot was an admin and is now a plain
    // member — it can no longer manage the voice chat, so it says so
    // and leaves. Any other transition is not ours to act on.
    if (upd.old_status != "administrator" || upd.new_status != "member")
        return;
    if (bot_id_ != 0 && upd.user_id != bot_id_) return;
    CommandContext ctx;
    ctx.message.chat.id = upd.chat_id;
    ctx.message.message_id = 0;
    ctx.command = "start";
    replyHtml(ctx, ui_texts::kDemoted);
    tg_.leaveChat(upd.chat_id);
}

bool Dispatcher::handleAdminTransition(const TgChatMemberUpdate& upd) {
    // Non-bot member transition touching administrator/creator status
    // (remix chat_member_updated): a promotion, demotion, or removal
    // of an admin makes the cached admin list stale, so re-fetch it
    // now (cachedAdmins with reload re-reads getChatAdministrators
    // and cacheSets the fresh list) instead of waiting out the 10
    // min TTL. Ordinary member joins/leaves touch no admin status
    // and refresh nothing.
    bool touches_admin = upd.old_status == "administrator" ||
                         upd.old_status == "creator" ||
                         upd.new_status == "administrator" ||
                         upd.new_status == "creator";
    if (!touches_admin) return false;
    cachedAdmins(upd.chat_id, true);
    return true;
}

// --- inline queries (§13, Phase 9 gaps) ------------------------------------

void Dispatcher::noteLastChat(int64_t user_id, int64_t chat_id) {
    std::string key = "last_chat:" + std::to_string(user_id);
    std::string val = std::to_string(chat_id);
    auto cur = store_.get(key);
    if (cur && *cur == val) return;  // already current: no disk write
    store_.set(key, val);
}

int64_t Dispatcher::inlineChatId(int64_t user_id) const {
    auto v = store_.get("last_chat:" + std::to_string(user_id));
    if (!v) return 0;
    try {
        return std::stoll(*v);
    } catch (...) {
        return 0;
    }
}

std::string Dispatcher::inlineModeOf(const std::string& query,
                                     std::string& arg_out) {
    // Mirrors vc-ts resolvers.js inlineMode exactly (same order):
    // exact np/s/l/help; "lib|del|search <arg>"; bare lib/del/search;
    // <3 chars -> hint; otherwise a search for the whole query.
    std::string q = trim(query);
    arg_out.clear();
    if (q.empty()) return "hint";
    std::string lower = lowerStr(q);
    if (lower == "np") return "np";
    if (lower == "s") return "s";
    if (lower == "l") return "l";
    if (lower == "help") return "help";
    size_t space = q.find_first_of(" \t\r\n");
    if (space != std::string::npos) {
        std::string head = lowerStr(q.substr(0, space));
        std::string rest = trim(q.substr(space + 1));
        if ((head == "lib" || head == "del" || head == "audio" ||
             head == "search") &&
            !rest.empty()) {
            arg_out = rest;
            return head;
        }
    }
    if (lower == "lib" || lower == "del" || lower == "audio" ||
        lower == "search")
        return lower;
    if (utf8Len(q) < 3) return "hint";
    arg_out = q;
    return "search";
}

Json Dispatcher::inlineArticleResult(const std::string& id,
                                     const std::string& title,
                                     const std::string& description,
                                     const std::string& message_text,
                                     const std::string& thumb_url) {
    // Plain-text message (no parse_mode): titles and lyrics can
    // contain '<' '>' '&' that would break HTML parsing.
    Json content = Json::objectOf({{"message_text", Json(message_text)}});
    Json r = Json::objectOf({
        {"type", Json("article")},
        {"id", Json(id)},
        {"title", Json(title)},
        {"input_message_content", content},
    });
    if (!description.empty()) r.set("description", Json(description));
    if (!thumb_url.empty()) r.set("thumb_url", Json(thumb_url));
    return r;
}

Json Dispatcher::inlineTrackResult(const Json& track, const std::string& id,
                                   bool with_button) {
    std::string title =
        track.find("title") ? track.find("title")->asString() : "";
    std::string artist =
        track.find("artist") ? track.find("artist")->asString() : "";
    std::string stream =
        track.find("stream_url") ? track.find("stream_url")->asString()
                                 : "";
    std::string url =
        track.find("url") ? track.find("url")->asString() : "";
    std::string thumb =
        track.find("thumbnail") ? track.find("thumbnail")->asString() : "";
    int64_t dur = track.find("duration_sec")
                      ? track.find("duration_sec")->asInt()
                      : 0;
    Json open_kb = Json(nullptr);
    if (with_button && !bot_username_.empty()) {
        // Search-result card keyboard (NoxBeats yt_key + Music163bot
        // guestKeyboard): a Copy link button for the track URL plus
        // the deep-link button that opens the bot with the track.
        // Serialised in the Bot API shape; answerInlineQuery's
        // inlineResult translation carries both kinds through to
        // TDLib (copy_text + url), so the sent result keeps them.
        std::string link_url = !url.empty() ? url : stream;
        InlineKeyboard card_kb = ui_texts::inlineSearchResultKeyboard(
            link_url, bot_username_, id);
        Json::Array rows;
        for (const auto& row : card_kb) {
            Json::Array brow;
            for (const auto& b : row) {
                Json bj = Json::objectOf({{"text", Json(b.text)}});
                if (!b.copy_text.empty())
                    bj.set("copy_text", Json::objectOf(
                                            {{"text", Json(b.copy_text)}}));
                else if (!b.url.empty())
                    bj.set("url", Json(b.url));
                else if (!b.callback_data.empty())
                    bj.set("callback_data", Json(b.callback_data));
                brow.push_back(bj);
            }
            rows.push_back(Json(brow));
        }
        if (!rows.empty())
            open_kb = Json::objectOf(
                {{"inline_keyboard", Json(rows)}});
    }
    if (!stream.empty()) {
        // Audio result (lemonic §6.7, navidrome §7.9.2/§7.9.7): the
        // audio's own title/performer/duration/thumbnail are used.
        // NOT a cached-audio result: the Track carries no file_id
        // (see phase9/port-core.md) — a plain audio result from the
        // direct stream URL is the honest form.
        Json r = Json::objectOf({
            {"type", Json("audio")},
            {"id", Json(id)},
            {"audio_url", Json(stream)},
            {"title", Json(title)},
            {"performer", Json(artist)},
        });
        if (dur > 0) r.set("audio_duration", Json(dur));
        if (!thumb.empty()) r.set("thumb_url", Json(thumb));
        r.set("caption", Json("<b>" + ui_texts::htmlEscape(title) +
                              "</b> - " + ui_texts::htmlEscape(artist)));
        r.set("parse_mode", Json("HTML"));
        if (!open_kb.isNull()) r.set("reply_markup", open_kb);
        return r;
    }
    // Article fallback: a page URL is not playable audio. YouTube /
    // lemonic search results carry url only; JioSaavn carries a
    // stream_url and takes the audio branch above. The [Open in
    // Parlay Bot] button is the functional path to the track.
    std::string desc = artist;
    std::string dur_str = track.find("duration_str")
                              ? track.find("duration_str")->asString()
                              : "";
    if (dur_str.empty() && dur > 0) dur_str = ui_texts::mmss(dur);
    if (!dur_str.empty()) desc += " · " + dur_str;
    std::string msg = artist + " — " + title;
    if (!url.empty()) msg += "\n" + url;
    Json r = inlineArticleResult(id, title, desc, msg, thumb);
    if (!open_kb.isNull()) r.set("reply_markup", open_kb);
    return r;
}

void Dispatcher::storeInlineResults(int64_t user_id, const Json& results) {
    store_.set("inlinesearch:" + std::to_string(user_id), results.dump());
}

bool Dispatcher::loadInlineTrack(int64_t user_id, const std::string& track_id,
                                 Json& track_out) {
    auto v = store_.get("inlinesearch:" + std::to_string(user_id));
    if (!v || v->empty()) return false;
    Json results;
    try {
        results = Json::parse(*v);
    } catch (...) {
        return false;
    }
    if (!results.isArray()) return false;
    for (const auto& t : results.asArray()) {
        if (t.find("id") && t.find("id")->asString() == track_id) {
            track_out = t;
            return true;
        }
    }
    return false;
}

void Dispatcher::handleInlineQuery(const TgInlineQuery& iq) {
    // Silent auth rule (§13): non-allowed users get no results at all.
    if (isBlUser(iq.from.id) ||
        (maintenanceOn() && !isSudo(iq.from.id))) {
        std::string err;
        tg_.answerInlineQueryEx(iq.id, Json(Json::Array{}), 0, true, "", "", &err);
        return;
    }
    if (lowerStr(trim(iq.query)) == "compass") {
        handleInlineCompass(iq);
        return;
    }
    auto answer_empty = [&](int cache_time) {
        std::string err;
        tg_.answerInlineQueryEx(iq.id, Json(Json::Array{}), cache_time,
                                true, "", "", &err);
    };
    if (lowerStr(trim(iq.query)) == "room") {
        // Confirm-to-create: only the initiating user can confirm;
        // activation is idempotent in the backend callback record.
        std::string cb = listenRoomCallback(
            iq.from.id, "activate_room",
            Json::objectOf({{"duration", Json(int64_t{7200})}}));
        if (cb.empty()) {
            answer_empty(0);
            return;
        }
        Json art = inlineArticleResult(
            "room", "Create a Parlay room",
            "Confirm to create one personal room",
            "Parlay room preview. Only the initiating user can "
            "confirm creation.",
            "");
        Json button = Json::objectOf({{"text", Json("Confirm room")},
                                      {"callback_data", Json(cb)}});
        Json row = Json(Json::Array{button});
        art.set("reply_markup",
                Json::objectOf({{"inline_keyboard",
                                 Json(Json::Array{row})}}));
        std::string err;
        tg_.answerInlineQueryEx(iq.id, Json(Json::Array{art}), 0, true,
                                "", "", &err);
        return;
    }
    std::string arg;
    std::string mode = inlineModeOf(iq.query, arg);
    if (mode == "hint") {
        std::string err;
        tg_.answerInlineQuery(iq.id, Json(Json::Array{}), 30,
                              ui_texts::kInlineHintText, "help", &err);
        return;
    }
    if (mode == "help") {
        Json results = Json(Json::Array{
            inlineArticleResult("help1", ui_texts::kInlineHelpTitle1, "",
                                ui_texts::kInlineHelpMessage, ""),
            inlineArticleResult("help2", ui_texts::kInlineHelpTitle2, "",
                                ui_texts::kInlineHelpMessage, ""),
        });
        std::string err;
        tg_.answerInlineQuery(iq.id, results, 3600, "", "", &err);
        return;
    }
    if (mode == "search" && arg.empty()) {
        Json results = Json(Json::Array{inlineArticleResult(
            "keyword", ui_texts::kInlineNeedKeyword, "",
            ui_texts::kInlineNeedKeyword, "")});
        std::string err;
        tg_.answerInlineQuery(iq.id, results, 3600, "", "", &err);
        return;
    }
    // np/s/l need the chat the user is playing in (ruling 2). No
    // known chat -> the engine cannot answer them: empty, honestly.
    int64_t chat_id = 0;
    bool need_chat = mode == "np" || mode == "s" || mode == "l";
    if (need_chat) {
        chat_id = inlineChatId(iq.from.id);
        if (chat_id == 0) {
            answer_empty(0);
            return;
        }
    }
    Json body = Json::objectOf({
        {"query", Json(iq.query)},
        {"user_id", Json(iq.from.id)},
    });
    if (need_chat) body.set("chat_id", Json(chat_id));
    IpcResult r = ipc_.post("inline", body, 15);
    if (!r.ok) {
        // Engine down: answer empty rather than leaving the query
        // hanging (Telegram shows "no results" instead of an error).
        answer_empty(0);
        return;
    }
    const Json* results = r.data.find("results");
    if (!results || results->size() == 0) {
        if (mode == "search") {
            Json art = Json(Json::Array{inlineArticleResult(
                "noresults", ui_texts::kInlineNoResults, "",
                ui_texts::kInlineNoResults, "")});
            std::string err;
            tg_.answerInlineQuery(iq.id, art, 60, "", "", &err);
            return;
        }
        // np/s/l/lib/del with nothing: empty results (§13).
        answer_empty(0);
        return;
    }
    if (mode == "l") {
        // The engine returns the current track only — the lyrics text
        // comes from /v1/lyrics with the same chat_id (ruling 3).
        const Json& track = results->asArray()[0];
        std::string title = track.find("title")
                                ? track.find("title")->asString()
                                : "";
        std::string artist = track.find("artist")
                                 ? track.find("artist")->asString()
                                 : "";
        // vc.lyrics is POST /v1/lyrics in the service (body
        // {chat_id}); the contract writes GET, but the GET form 404s
        // — the route sits behind vc-ts's POST-only gate (main.js).
        // Flagged for the coordinator in phase9/port-core.md.
        Json lbody = Json::objectOf({{"chat_id", Json(chat_id)}});
        IpcResult lr = ipc_.post("lyrics", lbody, 15);
        std::string lyrics;
        if (lr.ok) {
            const Json* lx = lr.data.find("lyrics");
            if (lx) lyrics = lx->asString();
        }
        if (lyrics.empty()) {
            answer_empty(0);  // no lyrics for this track: empty (§13)
            return;
        }
        std::string plain = stripLrcTimestamps(lyrics);
        // The stripper ends every line with "\n", including the last:
        // drop the trailing blank lines so the article does not end
        // on an empty line.
        while (!plain.empty() &&
               (plain.back() == '\n' || plain.back() == '\r'))
            plain.pop_back();
        // Truncated to 4000 chars + "\n..." (§13): truncUtf8 cuts
        // safely at a UTF-8 boundary and appends "…", which is
        // swapped for the inventory's literal suffix.
        std::string cut = ui_texts::truncUtf8(plain, 4000);
        if (cut.size() >= 3 && cut.substr(cut.size() - 3) == "…")
            cut = cut.substr(0, cut.size() - 3) + "\n...";
        std::string desc = artist + " — " + headUtf8(plain, 100);
        Json art = Json(Json::Array{inlineArticleResult(
            "l", ui_texts::inlineLyricsTitle(title), desc,
            artist + " — " + title + "\n\n" + cut, "")});
        std::string err;
        tg_.answerInlineQueryEx(iq.id, art, 0, true, "", "", &err);
        return;
    }
    if (mode == "s") {
        // Share message for the current track (§13): "{artist} —
        // {title}\n{share url}". The track's own URL is the share URL
        // available here — minting a share.create link would name the
        // track, not a sender's share flow, so it is not used.
        const Json& track = results->asArray()[0];
        std::string title = track.find("title")
                                ? track.find("title")->asString()
                                : "";
        if (title.empty()) {
            answer_empty(0);
            return;
        }
        std::string artist = track.find("artist")
                                 ? track.find("artist")->asString()
                                 : "";
        std::string url =
            track.find("url") ? track.find("url")->asString() : "";
        if (url.empty() && track.find("stream_url"))
            url = track.find("stream_url")->asString();
        std::string thumb = track.find("thumbnail")
                                ? track.find("thumbnail")->asString()
                                : "";
        std::string msg = artist + " — " + title;
        if (!url.empty()) msg += "\n" + url;
        Json art = Json(
            Json::Array{inlineArticleResult("s", title, artist, msg, thumb)});
        std::string err;
        tg_.answerInlineQueryEx(iq.id, art, 0, true, "", "", &err);
        return;
    }
    if (mode == "np") {
        const Json& track = results->asArray()[0];
        std::string id =
            track.find("id") ? track.find("id")->asString() : "";
        if (id.empty()) {
            answer_empty(0);
            return;
        }
        std::string fid = ensureCachedFileId(track, iq.from.id);
        Json res = Json(Json::Array{
            fid.empty() ? inlineTrackResult(track, id, false)
                        : inlineCachedAudioResult(track, id, fid,
                                                  InlineKeyboard{})});
        std::string err;
        tg_.answerInlineQueryEx(iq.id, res, 0, true, "", "", &err);
        return;
    }
    if (mode == "lib" || mode == "audio" || mode == "del") {
        // Real library inline (item 13, music-bot inline.py):
        // lib = browse articles, audio = cached-audio results
        // (pre-upload on miss), del = delete-confirm articles.
        storeInlineResults(iq.from.id, *results);
        Json::Array out;
        for (const auto& t : results->asArray()) {
            std::string id = t.find("id") ? t.find("id")->asString() : "";
            std::string title =
                t.find("title") ? t.find("title")->asString() : "";
            if (id.empty() || title.empty()) continue;
            std::string artist =
                t.find("artist") ? t.find("artist")->asString() : "";
            std::string album =
                t.find("album") ? t.find("album")->asString() : "";
            std::string desc = artist;
            if (!album.empty()) desc += " · " + album;
            if (mode == "audio") {
                std::string fid = ensureCachedFileId(t, iq.from.id);
                if (!fid.empty()) {
                    out.push_back(inlineCachedAudioResult(
                        t, id, fid, InlineKeyboard{}));
                    continue;
                }
                // Honest fallback: article saying not cached yet.
                Json art = inlineArticleResult(
                    id, title, desc + " · not cached yet",
                    artist + " — " + title +
                        "\nSong not cached yet — open the bot and "
                        "download it first.",
                    "");
                out.push_back(art);
            } else if (mode == "del") {
                std::string token = mintTrackToken(id);
                Json art = inlineArticleResult(
                    id, title, desc,
                    "Delete from library?\n" + artist + " — " + title,
                    "");
                Json yes = Json::objectOf(
                    {{"text", Json("Delete")},
                     {"callback_data", Json("pl:del:yes:" + token)},
                     {"style", Json("danger")}});
                Json no = Json::objectOf(
                    {{"text", Json("Keep")},
                     {"callback_data", Json("pl:del:no:" + token)}});
                art.set("reply_markup",
                        Json::objectOf({{"inline_keyboard",
                                         Json(Json::Array{
                                             Json(Json::Array{yes, no})})}}));
                out.push_back(art);
            } else {  // lib
                std::string msg = artist + " — " + title;
                if (!album.empty()) msg += "\n" + album;
                Json art = inlineArticleResult(id, title, desc, msg, "");
                if (!bot_username_.empty()) {
                    Json btn = Json::objectOf(
                        {{"text", Json("Open in Parlay Bot")},
                         {"url", Json("https://t.me/" + bot_username_ +
                                      "?start=spotify----" + id)}});
                    art.set("reply_markup",
                            Json::objectOf({{"inline_keyboard",
                                             Json(Json::Array{Json(
                                                 Json::Array{btn})})}}));
                }
                out.push_back(art);
            }
        }
        std::string err;
        tg_.answerInlineQueryEx(iq.id, Json(out), 0, true, "", "", &err);
        return;
    }
    // Search results: one result per track, audio when a
    // stream_url is known, article otherwise.
    Json::Array out;
    for (const auto& t : results->asArray()) {
        std::string id = t.find("id") ? t.find("id")->asString() : "";
        std::string title =
            t.find("title") ? t.find("title")->asString() : "";
        if (id.empty() || title.empty()) continue;
        out.push_back(inlineTrackResult(t, id, true));
    }
    if (out.empty()) {
        Json art = Json(Json::Array{inlineArticleResult(
            "noresults", ui_texts::kInlineNoResults, "",
            ui_texts::kInlineNoResults, "")});
        std::string err;
        tg_.answerInlineQuery(iq.id, art, 60, "", "", &err);
        return;
    }
    storeInlineResults(iq.from.id, *results);
    std::string err;
    tg_.answerInlineQuery(iq.id, Json(out), 60, "", "", &err);
}

// One player verb for a chat, shared by the /menu panel and the card
// buttons. No replies here — the caller answers the toast and
// re-renders the card. Returns false + error when nothing is playing
// or the backend refuses.
bool Dispatcher::playerAction(int64_t chat_id, const std::string& verb,
                              int64_t user_id, const TgCallbackQuery* cq,
                              std::string& error) {
    CommandContext ctx;
    ctx.message.chat.id = chat_id;
    ctx.message.from.id = user_id;
    if (cq) ctx.message.from = cq->from;
    ctx.command = "player";
    Json np, track;
    auto need_now = [&]() {
        return nowPlaying(chat_id, np, track);
    };
    if (verb == "pause") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        IpcResult r = vcCall(ctx, "pause",
                             Json::objectOf({{"chat_id", Json(chat_id)}}));
        if (!r.ok) {
            error = r.error_message;
            return false;
        }
        // The backend's pause is the pause (it owns the audio).
        return true;
    }
    if (verb == "resume") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        IpcResult r = vcCall(ctx, "resume",
                             Json::objectOf({{"chat_id", Json(chat_id)}}));
        if (!r.ok) {
            error = ui_texts::kToastResumeFailed;
            return false;
        }
        // The backend's resume is the resume (it owns the audio).
        return true;
    }
    if (verb == "replay") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        IpcResult r = vcCall(ctx, "seek",
                             Json::objectOf({
                                 {"chat_id", Json(chat_id)},
                                 {"position_sec", Json(static_cast<int64_t>(0))},
                             }));
        if (!r.ok) {
            error = r.error_message;
            return false;
        }
        // The backend's seek is the seek (it owns the audio).
        return true;
    }
    if (verb == "skip") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        IpcResult r = vcCall(ctx, "skip",
                             Json::objectOf({{"chat_id", Json(chat_id)}}));
        if (!r.ok) {
            error = r.error_message;
            return false;
        }
        Json np2, track2;
        if (!nowPlaying(chat_id, np2, track2)) {
            // Queue ran dry: the backend stopped, so the call is
            // inactive (onSkip behaviour).
            setCallActive(chat_id, false);
            error = ui_texts::kToastSkipEmpty;
            return false;
        }
        // The backend's skip is the skip (it owns the audio).
        return true;
    }
    if (verb == "stop") {
        IpcResult r = vcCall(ctx, "stop",
                             Json::objectOf({{"chat_id", Json(chat_id)}}));
        if (!r.ok) {
            error = r.error_message;
            return false;
        }
        setCallActive(chat_id, false);
        setChatRtField(chat_id, "loop", "0");
        setChatRtField(chat_id, "speed", "1.0");
        setChatRtField(chat_id, "bass", "0");
        setChatRtField(chat_id, "muted", "0");
        return true;
    }
    if (verb == "mute" || verb == "unmute") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        std::string be;
        if (!muteVoice(chat_id, verb == "mute", be)) {
            error = be;
            return false;
        }
        return true;
    }
    if (verb == "seek15" || verb == "seekback15") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        int64_t pos = np.find("position_sec")
                          ? np.find("position_sec")->asInt()
                          : 0;
        int64_t dur = track.find("duration_sec")
                          ? track.find("duration_sec")->asInt()
                          : 0;
        int64_t next = verb == "seek15" ? pos + 15 : pos - 15;
        if (next < 0) next = 0;
        if (dur > 0 && next >= dur - 2) {
            error = ui_texts::toastSeekNearEnd(15);
            return false;
        }
        IpcResult r = vcCall(ctx, "seek",
                             Json::objectOf({
                                 {"chat_id", Json(chat_id)},
                                 {"position_sec", Json(next)},
                             }));
        if (!r.ok) {
            error = ui_texts::fmt(ui_texts::kToastSeekFailed,
                                  {{"error", r.error_message}});
            return false;
        }
        // The backend's seek is the seek (it owns the audio).
        return true;
    }
    if (verb == "autoplay") {
        bool on = !settingsFor(chat_id).autoplay;
        // The setting is written first (chat.settings autoplay also
        // writes through to the backend room); the vc.autoplay call
        // then confirms the engine side. Either failure rolls the
        // setting back, honestly — never a toast claiming success
        // over a refused toggle.
        if (!setSetting(chat_id, "autoplay", Json(on))) {
            error = ui_texts::kSettingsSaveFailed;
            return false;
        }
        IpcResult r = vcCall(ctx, "autoplay",
                             Json::objectOf({
                                 {"chat_id", Json(chat_id)},
                                 {"enabled", Json(on)},
                             }));
        if (!r.ok) {
            // The engine refused: roll the toggle back, honestly.
            setSetting(chat_id, "autoplay", Json(!on));
            error = r.error_message;
            return false;
        }
        error = on ? ui_texts::kToastAutoplayOn
                   : ui_texts::kToastAutoplayOff;
        return true;
    }
    if (verb == "thumb") {
        bool on = !settingsFor(chat_id).thumbnails;
        if (!setSetting(chat_id, "thumbnails", Json(on))) {
            error = ui_texts::kSettingsSaveFailed;
            return false;
        }
        error = on ? ui_texts::kToastThumbOn : ui_texts::kToastThumbOff;
        return true;
    }
    if (verb == "shuffle") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        IpcResult r = vcCall(ctx, "shuffle",
                             Json::objectOf({{"chat_id", Json(chat_id)}}));
        if (!r.ok) {
            error = r.error_message;
            return false;
        }
        error = ui_texts::kToastShuffle;
        return true;
    }
    if (verb == "voldec" || verb == "volinc") {
        // Volume is NOT one of the 15 settings keys — the backend
        // room owns the live volume. The core keeps only the last
        // stepped value (runtime hash) so the +/- buttons can step
        // from it; the vc.volume call is the authority.
        int v = static_cast<int>(chatRtIntField(chat_id, "volume", 100));
        v += verb == "volinc" ? 10 : -10;
        if (!applyVolume(ctx, chat_id, v, error)) return false;
        return true;
    }
    if (verb == "refresh") {
        if (!need_now()) {
            error = ui_texts::kToastNothingPlaying;
            return false;
        }
        error = ui_texts::kToastPanelUpdated;
        return true;
    }
    error = ui_texts::kToastUnknownAction;
    return false;
}

// --- callback sub-handlers: help / start / close / player / queue ---------
void Dispatcher::cbHelp(const TgCallbackQuery& cq,
                        const std::vector<std::string>& parts) {
    std::string topic = parts.size() > 2 ? parts[2] : "";
    if (topic.empty() || topic == "main") {
        answerCb(cq, ui_texts::kHelpBackToast);
        editCbCard(cq, helpMenuText(), ui_texts::helpMenuKeyboard());
        return;
    }
    std::string text = ui_texts::fmt(
        ui_texts::helpTopicText(topic),
        {{"bot", ui_texts::htmlEscape(bot_username_)}});
    if (text.empty()) {
        answerCb(cq, ui_texts::kHelpUnknownCategory, true);
        return;
    }
    answerCb(cq, ui_texts::helpTopicTitle(topic));
    editCbCard(cq, text, ui_texts::helpTopicKeyboard());
}

void Dispatcher::cbStart(const TgCallbackQuery& cq) {
    // Back from the help menu (or any card) to the start card.
    editCbCard(cq, startPmText(cq.from),
               ui_texts::startPmKeyboard(bot_username_, cfg_.updates_url,
                                         cfg_.support_url, cfg_.source_url));
    answerCb(cq, "");
}

void Dispatcher::cbClose(const TgCallbackQuery& cq) {
    if (cq.has_message) tg_.deleteMessage(cq.chat_id, cq.message_id);
    answerCb(cq, "");
}

void Dispatcher::cbPlayer(const TgCallbackQuery& cq,
                          const std::vector<std::string>& parts) {
    // pl:player:<verb>:<chat_id>[:<token>]
    // pl:player:progress:<chat_id> — no-op label button.
    // pl:player:confirm:<verb>:<chat_id>
    // pl:player:playnow:<chat_id>:<token> / addlist:<chat_id>:<token>
    if (parts.size() < 3) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    if (verb == "progress") {
        answerCb(cq, "");
        return;
    }
    int64_t chat_id = cq.chat_id;
    std::string token;
    if (verb == "confirm") {
        // pl:player:confirm:<verb>:<chat_id>
        if (parts.size() < 5) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        const std::string& cverb = parts[3];
        try {
            chat_id = std::stoll(parts[4]);
        } catch (...) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        if (!callbackCanControl(chat_id, cq.from.id)) {
            answerCb(cq, ui_texts::kToastNotAllowed, true);
            return;
        }
        if (cverb == "resume") {
            std::string err;
            if (!playerAction(chat_id, "resume", cq.from.id, &cq, err)) {
                answerCb(cq, err, true);
                return;
            }
            answerCb(cq, ui_texts::toastResumed(0));
            refreshCard(cq, chat_id);
            return;
        }
        if (cverb == "unmute") {
            std::string err;
            if (!playerAction(chat_id, "unmute", cq.from.id, &cq, err)) {
                answerCb(cq, err, true);
                return;
            }
            answerCb(cq, ui_texts::kToastUnmuted);
            refreshCard(cq, chat_id);
            return;
        }
        if (cverb == "stop") {
            std::string err;
            if (!playerAction(chat_id, "stop", cq.from.id, &cq, err)) {
                answerCb(cq, err, true);
                return;
            }
            answerCb(cq, ui_texts::kToastStopped);
            editCbCard(cq, stoppedCardText(cq), InlineKeyboard{});
            return;
        }
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    // Plain verbs carry the chat id in parts[3]. Token verbs
    // (playnow/addlist) carry only the token — cbPlayerToken emits
    // "pl:player:<verb>:<token>" — and the chat comes from the
    // callback's own message.
    if (verb == "playnow" || verb == "addlist" || verb == "download") {
        if (parts.size() < 4) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        token = parts[3];
        chat_id = cq.chat_id;
    } else if (parts.size() > 3) {
        try {
            chat_id = std::stoll(parts[3]);
        } catch (...) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
    }
    // The /menu control panel shares these callbacks (§4, remix
    // §2.3) but has its own rule: only the user who ran /menu may
    // press, and everyone else is silently ignored (empty answer,
    // no toast). The panel is the stored panel message for the chat.
    bool is_panel = false;
    if (cq.has_message) {
        auto pm = store_.get("panelmsg:" + std::to_string(chat_id));
        if (pm) {
            try {
                is_panel = std::stoll(*pm) == cq.message_id;
            } catch (...) {
            }
        }
    }
    if (is_panel) {
        int64_t panel_user = 0;
        auto pu = store_.get("paneluser:" + std::to_string(chat_id));
        if (pu) {
            try {
                panel_user = std::stoll(*pu);
            } catch (...) {
            }
        }
        if (panel_user != 0 && cq.from.id != panel_user) {
            answerCb(cq, "");
            return;
        }
    } else if (!callbackCanControl(chat_id, cq.from.id)) {
        answerCb(cq, ui_texts::kToastNotAllowed, true);
        return;
    }
    if (verb == "playnow") {
        // Legacy Play Now button (pre-Tier 3 queued cards still
        // carry pl:player:playnow:<token>): same move as the new
        // pl:play:force button — the old stop-then-replay shape
        // cleared the whole queue to interrupt, which is not what
        // Play Now means anymore.
        forcePlayNext(cq, chat_id, token);
        return;
    }
    if (verb == "addlist") {
        Json item;
        int64_t pos = 0;
        if (!resolveQueueToken(chat_id, token, item, pos)) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        const Json* t = item.find("track");
        if (!t) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        Json list = playlistOf(store_, cq.from.id);
        std::string id = t->find("id") ? t->find("id")->asString() : "";
        for (const auto& it : list.asArray()) {
            const Json* iid = it.find("id");
            if (iid && iid->asString() == id) {
                answerCb(cq, ui_texts::kToastAlreadyInPlaylist);
                return;
            }
        }
        if (list.size() >= kPlaylistMax) {
            answerCb(cq, ui_texts::kToastPlaylistFull, true);
            return;
        }
        Json::Array arr = list.asArray();
        arr.push_back(*t);
        savePlaylist(store_, cq.from.id, Json(arr));
        answerCb(cq, ui_texts::kToastAddedToPlaylist);
        return;
    }
    if (verb == "download") {
        // Minimal-card Download pill: download the playing track
        // through the normal /download flow.
        Json item;
        int64_t pos = 0;
        if (!resolveQueueToken(chat_id, token, item, pos)) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        const Json* t = item.find("track");
        std::string query;
        if (t) {
            if (const Json* u = t->find("url"))
                query = u->asString();
            if (query.empty() && t->find("title"))
                query = t->find("title")->asString();
        }
        if (query.empty()) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        answerCb(cq, "");
        CommandContext ctx;
        ctx.message.chat.id = chat_id;
        ctx.message.message_id = cq.message_id;
        ctx.message.from = cq.from;
        ctx.command = "download";
        ctx.args = query;
        onDownload(ctx);
        return;
    }
    if (verb == "stop") {
        // Stop asks first — but only when there is something to ask
        // about: paused (resume?) or muted (unmute?). Playing
        // normally, the stop goes through at once.
        Json np, track;
        bool paused = false;
        bool muted = false;
        if (nowPlaying(chat_id, np, track)) {
            if (const Json* p = np.find("paused")) paused = p->asBool();
            if (const Json* p = np.find("is_paused")) paused = p->asBool();
            if (const Json* m = np.find("is_muted")) muted = m->asBool();
            if (chatRtField(chat_id, "muted", "0") == "1") muted = true;
        }
        if (!paused && !muted) {
            std::string err;
            if (!playerAction(chat_id, "stop", cq.from.id, &cq, err)) {
                answerCb(cq, err, true);
                return;
            }
            answerCb(cq, ui_texts::kToastStopped);
            editCbCard(cq, stoppedCardText(cq), InlineKeyboard{});
            return;
        }
        answerCb(cq, "");
        if (paused)
            editCbCard(cq, ui_texts::kStopConfirmPaused,
                       ui_texts::stopConfirmKeyboard(chat_id, true));
        else
            editCbCard(cq, ui_texts::kStopConfirmMuted,
                       ui_texts::stopConfirmKeyboard(chat_id, false));
        return;
    }
    // Plain control verbs.
    Json np, track;
    int64_t pos = 0;
    if (nowPlaying(chat_id, np, track)) {
        pos = np.find("position_sec") ? np.find("position_sec")->asInt()
                                      : 0;
    }
    std::string err;
    if (!playerAction(chat_id, verb, cq.from.id, &cq, err)) {
        answerCb(cq, err, true);
        if (err == ui_texts::kToastSkipEmpty) {
            if (is_panel)
                refreshPanel(cq, chat_id);
            else
                editCbCard(cq, stoppedCardText(cq), InlineKeyboard{});
        }
        return;
    }
    // Success toast per verb (playerAction puts the toggle/vol toast
    // in err; the rest have their own).
    if (verb == "pause") answerCb(cq, ui_texts::toastPaused(pos));
    else if (verb == "resume") answerCb(cq, ui_texts::toastResumed(pos));
    else if (verb == "replay")
        answerCb(cq, ui_texts::fmt(ui_texts::kToastReplayedBy,
                                   {{"user", displayName(cq.from)}}));
    else if (verb == "skip")
        answerCb(cq, ui_texts::fmt(ui_texts::kToastSkippedBy,
                                   {{"user", displayName(cq.from)}}));
    else if (verb == "mute") answerCb(cq, ui_texts::kToastMuted);
    else if (verb == "unmute") answerCb(cq, ui_texts::kToastUnmuted);
    else if (verb == "seek15") answerCb(cq, ui_texts::toastSeekFwd(15));
    else if (verb == "seekback15") answerCb(cq, ui_texts::toastSeekBack(15));
    else answerCb(cq, err);  // autoplay/thumb/shuffle/vol/refresh
    if (is_panel)
        refreshPanel(cq, chat_id);
    else
        refreshCard(cq, chat_id);
}

// --- Play Now force (queue-port Tier 3, item 23) -------------------------
bool Dispatcher::forcePlayNext(const TgCallbackQuery& cq, int64_t chat_id,
                               const std::string& token) {
    // The tapper must be allowed to control playback in this chat
    // (same gate as the player buttons).
    if (!callbackCanControl(chat_id, cq.from.id)) {
        answerCb(cq, ui_texts::kToastNotAllowed, true);
        return false;
    }
    Json item;
    int64_t pos = 0;
    if (!resolveQueueToken(chat_id, token, item, pos)) {
        // Stale card: settle it visibly, never a dead button.
        settleQueueCard(chat_id, token, "Removed from queue");
        answerCb(cq, ui_texts::kToastExpired, true);
        return false;
    }
    const Json* t = item.find("track");
    std::string id = t && t->find("id") ? t->find("id")->asString() : "";
    if (id.empty()) {
        answerCb(cq, ui_texts::kToastInvalidRequest, true);
        return false;
    }
    std::string want_title = t && t->find("title") ? t->find("title")->asString() : "";
    answerCb(cq, "Playing " + want_title);
    playnow_handled_[chat_id] = id;
    CommandContext ctx;
    ctx.message.chat.id = chat_id;
    IpcResult r = vcCall(ctx, "play_next",
                         Json::objectOf({{"chat_id", Json(chat_id)},
                                         {"track_id", Json(id)}}));
    if (!r.ok) {
        playnow_handled_.erase(chat_id);
        std::string e; tg_.sendMessageHtml(chat_id, "<b>Could not play that</b>", InlineKeyboard{}, 0, &e);
        return false;
    }
    if (const Json* adv = r.data.find("advanced"); adv && !adv->asBool())
        playnow_handled_.erase(chat_id);
    // Play Now actually plays it (backend joins + advances onto
    // the track). Feedback always: toast, this card settles to
    // Now Playing, and the main Playing card refreshes.
    const Json* np = r.data.find("now_playing");
    const Json* cur = np ? np->find("track") : nullptr;
    std::string cur_id =
        cur && cur->find("id") ? cur->find("id")->asString() : "";
    bool playing_now = cur_id == id;
    if (const Json* pn = r.data.find("playing_now"))
        playing_now = pn->asBool();
    setCallActive(chat_id, true);
    std::string title = cur && cur->find("title")
                            ? cur->find("title")->asString() : "";
    (void)playing_now; (void)title; // already answered immediately above
    if (np && cur && !cur->isNull()) {
        int64_t old_id = 0; bool old_photo = false;
        bool had_old = cardInfo(chat_id, old_id, old_photo);
        if (cq.has_message && cq.message_id > 0) {
            // Queue message edits into full Now Playing card.
            refreshCardText(chat_id, cq.message_id, false, *np);
            store_.del("qcard:" + std::to_string(chat_id) + ":" + token);
            recordCard(chat_id, cq.message_id, false);
            reportCardId(chat_id, id, cq.message_id);
            if (had_old && old_id != cq.message_id)
                tg_.deleteMessage(chat_id, old_id);
        } else {
            int64_t new_id = sendNowPlayingCard(chat_id, *np, "");
            if (had_old && new_id > 0 && old_id != new_id)
                tg_.deleteMessage(chat_id, old_id);
        }
    }
    return true;
}

void Dispatcher::cbPlay(const TgCallbackQuery& cq,
                        const std::vector<std::string>& parts) {
    // pl:play:force:<chat_id>:<token>
    if (parts.size() < 5 || parts[2] != "force") {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    int64_t chat_id = 0;
    try {
        chat_id = std::stoll(parts[3]);
    } catch (...) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    // The button sits on a message in the chat it acts on; a chat
    // id that does not match the callback's own message is a stale
    // or forged tap.
    if (cq.has_message && chat_id != cq.chat_id) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    forcePlayNext(cq, chat_id, parts[4]);
}

void Dispatcher::cbQueue(const TgCallbackQuery& cq,
                         const std::vector<std::string>& parts) {
    // pl:queue:more:<chat_id> / pl:queue:del:<chat_id>:<token>
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    int64_t chat_id = 0;
    try {
        chat_id = std::stoll(parts[3]);
    } catch (...) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (!callbackCanControl(chat_id, cq.from.id)) {
        answerCb(cq, ui_texts::kToastNotAllowed, true);
        return;
    }
    if (verb == "more") {
        std::string text;
        InlineKeyboard kb;
        std::string thumb;
        if (!buildQueueCard(chat_id, true, text, kb, thumb)) {
            answerCb(cq, ui_texts::kToastNothingPlaying, true);
            return;
        }
        answerCb(cq, "");
        // The card kind decides the edit method (photo caption vs
        // text); editCbCard reads the recorded card info.
        editCbCard(cq, text, kb);
        return;
    }
    if (verb == "shuffle") {
        CommandContext ctx; ctx.message.chat.id=chat_id; ctx.message.from=cq.from;
        IpcResult r=vcCall(ctx,"queue",Json::objectOf({{"chat_id",Json(chat_id)},{"action",Json("shuffle")}}));
        if(!r.ok){answerCb(cq,"Need at least two waiting tracks to shuffle.",true);return;}
        store_.set("queue_shuffled:"+std::to_string(chat_id),"1"); answerCb(cq,"Shuffled.");
        std::string text; InlineKeyboard kb; std::string thumb; ui_texts::CardTrack now; std::vector<ui_texts::CardTrack> up; std::size_t total=0;
        if(buildQueueCard(chat_id,false,text,kb,thumb,&now,&up,&total)){ auto card=rich_ui::queueCard(now,up,total,kb,text,chat_id,true); std::string err; if(!(card.ok&&tg_.editRichMessage(chat_id,cq.message_id,card.message,card.keyboard,&err))) editCbCard(cq,text,kb); }
        return;
    }
    if (verb == "del") {
        if (parts.size() < 5) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        Json item;
        int64_t pos = 0;
        if (!resolveQueueToken(chat_id, parts[4], item, pos)) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        CommandContext ctx;
        ctx.message.chat.id = chat_id;
        ctx.message.from = cq.from;
        ctx.command = "queue";
        IpcResult r = vcCall(ctx, "queue",
                             Json::objectOf({
                                 {"chat_id", Json(chat_id)},
                                 {"action", Json("remove")},
                                 {"position", Json(pos)},
                             }));
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, ui_texts::kToastQueueRemoved);
        // Keep the expanded view when the delete came from it
        // (":all" suffix, Yukki qdel shown-count carry).
        bool show_all = parts.size() > 5 && parts[5] == "all";
        std::string text;
        InlineKeyboard kb;
        std::string thumb;
        if (buildQueueCard(chat_id, show_all, text, kb, thumb))
            editCbCard(cq, text, kb);
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::cbSet(const TgCallbackQuery& cq,
                       const std::vector<std::string>& parts) {
    // pl:set:<key> / pl:set:info:<key> / pl:set:timer:<n> / pl:set:main
    // Settings are admin-only (sudo or chat admin) and group-only.
    if (parts.size() < 3) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (cq.chat_id > 0) {
        answerCb(cq, ui_texts::kSettingsGroupOnly, true);
        return;
    }
    // Page state rides in the callback as a trailing ":pg<n>"
    // segment (user order 2026-12-12): toggles re-render the
    // same page, Back from quality/sub-screens returns exactly
    // where the user left. Legacy callbacks without it map the
    // key to its page.
    int page = -1;
    for (const auto& part : parts)
        if (part.rfind("pg", 0) == 0 && part.size() > 2) {
            try { page = std::stoi(part.substr(2)); } catch (...) {}
        }
    auto key_page = [](const std::string& k) {
        if (k == "adminmode" || k == "playmode" || k == "cmddelete" ||
            k == "cleanmode" || k == "cleanduration")
            return 0;
        if (k == "nothumb" || k == "autoplay" || k == "autodelete" ||
            k == "timer")
            return 1;
        return 2;
    };
    auto render_settings = [&](const ui_texts::ChatSettings& st,
                               int pg) {
        pg = ui_texts::clampSettingsPage(pg);
        std::string title;
        auto t = store_.get("chat_title:" + std::to_string(cq.chat_id));
        title = t ? *t : std::to_string(cq.chat_id);
        std::string text =
            ui_texts::settingsPageText(title, cq.chat_id, st, pg);
        if (!settingsLive(cq.chat_id)) text += kSettingsDegradedSuffix;
        auto card = rich_ui::settingsPageCard(
            title, st, pg, ui_texts::settingsKeyboard(st, pg), text);
        std::string err;
        if (card.ok && tg_.editRichMessage(cq.chat_id, cq.message_id,
                                           card.message, card.keyboard,
                                           &err))
            return;
        editCbCard(cq, text, ui_texts::settingsKeyboard(st, pg));
    };
    if (parts[2] == "main") {
        answerCb(cq, "");
        render_settings(chatSettings(cq.chat_id), 0);
        return;
    }
    if (parts[2] == "pg") {  // Back/Next navigation
        int target = -1;
        if (parts.size() > 3) {
            try { target = std::stoi(parts[3]); } catch (...) {}
        }
        if (target < 0 || target >= ui_texts::settingsPageCount()) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        answerCb(cq, "");
        render_settings(chatSettings(cq.chat_id), target);
        return;
    }
    if (parts[2] == "info") {
        if (parts.size() < 4) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        answerCb(cq, ui_texts::settingInfoText(parts[3]), true);
        return;
    }
    if (!isSudo(cq.from.id) && !isChatAdmin(cq.chat_id, cq.from.id)) {
        answerCb(cq, ui_texts::kDenyAdminCb, true);
        return;
    }
    ui_texts::ChatSettings s = chatSettings(cq.chat_id);
    ui_texts::ChatSettings before = s;  // pre-toggle snapshot: a failed
    // save re-renders the panel from this, never from the toggled copy.
    const std::string& key = parts[2];
    // Pagination / chat-music-download sub-screens (§9, IPC-6 keys):
    // bare tap shows the screen, the toggle keyboard sends :0/:1.
    if (key == "page" || key == "musicdl") {
        bool is_page = key == "page";
        if (parts.size() > 3 && parts[3].rfind("pg", 0) != 0) {
            if (parts[3] != "0" && parts[3] != "1") {
                answerCb(cq, ui_texts::kToastUnknownAction, true);
                return;
            }
            if (is_page)
                s.paginate_purge_old = parts[3] == "1";
            else
                s.chat_music_download = parts[3] == "1";
            if (!saveChatSettings(cq.chat_id, s)) {
                s = before;
                answerCb(cq, ui_texts::kSettingsSaveFailed, true);
            } else {
                answerCb(cq, ui_texts::kSettingsUpdated);
            }
        } else {
            answerCb(cq, "");
        }
        if (page >= 0) {
            render_settings(s, page);
            return;
        }
        editCbCard(cq,
                   is_page ? ui_texts::kSettingsPageScreen
                           : ui_texts::kSettingsMusicDlScreen,
                   ui_texts::settingsToggleKeyboard(
                       key, is_page ? s.paginate_purge_old
                                    : s.chat_music_download));
        return;
    }
    // Quality sub-screen (routing rows A96–A99, A102–A103):
    // pl:set:quality shows the screen; :br:<kbps> / :fr:<ms>
    // write one per-chat override via the generic chat.settings
    // set path (quality_bitrate_bps / quality_frame_ms);
    // :preset:<name> sets the voice-profile bitrate as a
    // per-chat override AND re-enables the DSP (a preset pick
    // always means "on"); :dsp:<0|1> flips the per-chat Opus
    // DSP switch (quality_dsp_enabled) — 0 is stock encoder
    // behavior, no custom Opus config applied; :reset clears
    // all seven quality_* overrides (JSON null) so the chat
    // falls back to parlay.toml / profile / default.
    // Out-of-range values are Unknown action, never stored.
    // Every change applies on the NEXT join (the card says so);
    // the screen is re-rendered from a fresh quality.get after
    // the write.
    if (key == "quality") {
        int from_page = page == 9 ? -1 : (page >= 0 ? page : 2);
        if (parts.size() == 3 ||
            (parts.size() == 4 && parts[3].rfind("pg", 0) == 0)) {
            answerCb(cq, "");
            renderQualityScreen(cq, from_page);
            return;
        }
        if (parts.size() >= 4 && parts[3] == "reset") {
            static const char* kQualityKeys[] = {
                "quality_bitrate_bps", "quality_frame_ms",
                "quality_complexity", "quality_vbr", "quality_fec",
                "quality_dtx", "quality_dsp_enabled"};
            bool ok = true;
            for (const char* k : kQualityKeys)
                ok = setSetting(cq.chat_id, k, Json(nullptr)) && ok;
            bool live = ok && applyQualityLive(cq.chat_id);
            answerCb(cq, !ok ? ui_texts::kSettingsSaveFailed
                             : live ? "Applied live"
                                    : "Saved — live apply failed",
                     !ok || !live);
            renderQualityScreen(cq, from_page);
            return;
        }
        if (parts.size() >= 5 && parts[3] == "preset") {
            int kbps = parts[4] == "ultra_320k"     ? 320
                       : parts[4] == "high_256k"    ? 256
                       : parts[4] == "standard_192k" ? 192
                                                      : -1;
            if (kbps < 0) {
                answerCb(cq, ui_texts::kToastUnknownAction, true);
                return;
            }
            bool ok = setSetting(cq.chat_id, "quality_bitrate_bps",
                                 Json(static_cast<int64_t>(kbps * 1000)));
            // A preset pick re-enables the DSP: the preset is a
            // quality choice, and quality settings are ignored
            // while the DSP is off.
            ok = setSetting(cq.chat_id, "quality_dsp_enabled",
                            Json(true)) &&
                 ok;
            bool live = ok && applyQualityLive(cq.chat_id);
            answerCb(cq, !ok ? ui_texts::kSettingsSaveFailed
                             : live ? "Applied live"
                                    : "Saved — live apply failed",
                     !ok || !live);
            renderQualityScreen(cq, from_page);
            return;
        }
        if (parts.size() >= 5 &&
            (parts[3] == "dsp" || parts[3] == "vbr" ||
             parts[3] == "fec" || parts[3] == "dtx" ||
             parts[3] == "cx")) {
            bool ok = false;
            if (parts[3] == "cx") {
                int v = -1;
                try { v = std::stoi(parts[4]); } catch (...) {}
                if (v != 5 && v != 8 && v != 10) {
                    answerCb(cq, ui_texts::kToastUnknownAction, true);
                    return;
                }
                ok = setSetting(cq.chat_id, "quality_complexity",
                                Json(static_cast<int64_t>(v)));
            } else {
                if (parts[4] != "0" && parts[4] != "1") {
                    answerCb(cq, ui_texts::kToastUnknownAction, true);
                    return;
                }
                std::string key = parts[3] == "dsp"
                                      ? "quality_dsp_enabled"
                                      : "quality_" + parts[3];
                ok = setSetting(cq.chat_id, key,
                                Json(parts[4] == "1"));
            }
            bool live = ok && applyQualityLive(cq.chat_id);
            answerCb(cq, !ok ? ui_texts::kSettingsSaveFailed
                             : live ? "Applied live"
                                    : "Saved — live apply failed",
                     !ok || !live);
            renderQualityScreen(cq, from_page);
            return;
        }
        if (parts.size() >= 5 &&
            (parts[3] == "br" || parts[3] == "fr")) {
            bool is_br = parts[3] == "br";
            int v = -1;
            try {
                v = std::stoi(parts[4]);
            } catch (...) {
            }
            bool valid =
                is_br ? (v == 128 || v == 160 || v == 192 || v == 256 ||
                         v == 320)
                      : (v == 10 || v == 20 || v == 40 || v == 60);
            if (!valid) {
                answerCb(cq, ui_texts::kToastUnknownAction, true);
                return;
            }
            bool ok = setSetting(
                cq.chat_id,
                is_br ? "quality_bitrate_bps" : "quality_frame_ms",
                Json(static_cast<int64_t>(is_br ? v * 1000 : v)));
            bool live = ok && applyQualityLive(cq.chat_id);
            answerCb(cq, !ok ? ui_texts::kSettingsSaveFailed
                             : live ? "Applied live"
                                    : "Saved — live apply failed",
                     !ok || !live);
            renderQualityScreen(cq, from_page);
            return;
        }
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (key == "timer") {
        if (parts.size() < 4) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        try {
            int n = std::stoi(parts[3]);
            if (n < 2 || n > 7) throw std::out_of_range("timer");
            s.auto_delete_min = n;
        } catch (...) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
    } else if (key == "adminmode") {
        s.admin_mode = (s.admin_mode + 1) % 3;
    } else if (key == "playmode") {
        s.play_mode = s.play_mode == "admins" ? "everyone" : "admins";
    } else if (key == "cmddelete") {
        s.cmd_delete = !s.cmd_delete;
    } else if (key == "cleanmode") {
        s.clean_delay_min = s.clean_delay_min == 0 ? 15 : 0;
    } else if (key == "cleanduration") {
        s.clean_delay_min = s.clean_delay_min == 15   ? 30
                            : s.clean_delay_min == 30 ? 60
                            : s.clean_delay_min == 60 ? 5
                                                      : 15;
    } else if (key == "nothumb") {
        s.thumbnails = !s.thumbnails;
    } else if (key == "autoplay") {
        s.autoplay = !s.autoplay;
    } else if (key == "silent") {
        s.silent = !s.silent;
    } else if (key == "transport") {
        s.transport = s.transport == "youtube" ? "parallel" : "youtube";
    } else if (key == "autoplaysource") {
        s.autoplay_source = s.autoplay_source == "transport_only" ? "any"
                            : s.autoplay_source == "any" ? "jiosaavn"
                            : s.autoplay_source == "jiosaavn" ? "youtube"
                                                              : "transport_only";
    } else if (key == "hourlypicks") {
        s.hourly_picks = !s.hourly_picks;
    } else if (key == "autodelete") {
        s.auto_delete = !s.auto_delete;
    } else {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    int stay = page >= 0 ? page : key_page(key);
    if (!saveChatSettings(cq.chat_id, s)) {
        answerCb(cq, ui_texts::kSettingsSaveFailed, true);
        render_settings(before, stay);
        return;
    }
    answerCb(cq, ui_texts::kSettingsUpdated);
    render_settings(s, stay);
}

void Dispatcher::cbLang(const TgCallbackQuery& cq,
                        const std::vector<std::string>& parts) {
    // pl:lang:select[:<origin>] / pl:lang:<code>[:<origin>]
    if (parts.size() < 3) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    std::string origin = parts.size() > 3 ? parts[3] : "start";
    if (parts[2] == "select") {
        answerCb(cq, "");
        editCbCard(cq, ui_texts::kLangPicker,
                   ui_texts::langPickerKeyboard(origin));
        return;
    }
    if (parts[2] != "en") {
        answerCb(cq, ui_texts::kToastFeatureUnavailable, true);
        return;
    }
    // Parlay is English-only; the picker offers English alone.
    if (settingsFor(cq.chat_id).language == "en") {
        answerCb(cq, ui_texts::kLangAlready);
    } else if (setSetting(cq.chat_id, "language", Json("en"))) {
        answerCb(cq, ui_texts::langUpdatedText("English"));
    } else {
        answerCb(cq, ui_texts::kSettingsSaveFailed, true);
    }
    // Return to the menu the picker came from.
    if (origin == "help") {
        editCbCard(cq, helpMenuText(), ui_texts::helpMenuKeyboard());
    } else if (origin == "settings") {
        std::string title;
        auto t = store_.get("chat_title:" + std::to_string(cq.chat_id));
        title = t ? *t : std::to_string(cq.chat_id);
        auto st = chatSettings(cq.chat_id);
        editCbCard(cq,
                   ui_texts::settingsPageText(title, cq.chat_id, st, 1),
                   ui_texts::settingsKeyboard(st, 1));
    } else {
        editCbCard(cq, startPmText(cq.from),
                   ui_texts::startPmKeyboard(bot_username_, cfg_.updates_url,
                                             cfg_.support_url,
                                             cfg_.source_url));
    }
}

void Dispatcher::cbDl(const TgCallbackQuery& cq,
                      const std::vector<std::string>& parts) {
    // pl:dl:cancel:<run_id> / pl:dl:fx:<run_id>:<effect>
    // pl:dl:zip:<run_id> / pl:dl:1by1:<run_id> (Spotify picker, §8)
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    const std::string& run_id = parts[3];
    if (verb == "go") {
        // pl:dl:go:<run_id> — the "Download N songs" button on a
        // collection card: start the bulk download stored by the
        // zip/1by1 pick (value: url\nchat_id\nmode).
        auto go = store_.get("dlgo:" + run_id);
        if (!go) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        std::string url = go->substr(0, go->find('\n'));
        std::string rest = go->substr(go->find('\n') + 1);
        int64_t chat_id = cq.chat_id;
        std::string mode = "files";
        size_t nl = rest.find('\n');
        try {
            chat_id = std::stoll(nl == std::string::npos
                                     ? rest
                                     : rest.substr(0, nl));
        } catch (...) {
        }
        if (nl != std::string::npos) mode = rest.substr(nl + 1);
        if (chat_id != cq.chat_id) {
            answerCb(cq, ui_texts::kToastDlWrongChat, true);
            return;
        }
        store_.del("dlgo:" + run_id);
        answerCb(cq, ui_texts::kDlFetching);
        deliverSpotifyCollection(cq, url, mode);
        return;
    }
    if (verb == "retry") {
        // pl:dl:retry:<run_id> — the "Check Again" button on a
        // track-not-available card: re-run the stored download
        // (value: action\nquery\nchat_id\nrequested_by).
        auto saved = store_.get("dlretry:" + run_id);
        if (!saved) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        std::vector<std::string> lines;
        {
            std::string rest = *saved;
            while (true) {
                size_t e = rest.find('\n');
                if (e == std::string::npos) {
                    lines.push_back(rest);
                    break;
                }
                lines.push_back(rest.substr(0, e));
                rest = rest.substr(e + 1);
            }
        }
        if (lines.size() < 4) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        std::string action = lines[0];
        std::string query = lines[1];
        int64_t chat_id = 0;
        int64_t requested_by = 0;
        try {
            chat_id = std::stoll(lines[2]);
            requested_by = std::stoll(lines[3]);
        } catch (...) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        if (chat_id != cq.chat_id) {
            answerCb(cq, ui_texts::kToastDlWrongChat, true);
            return;
        }
        bool url_action = action == "download/spotify" ||
                          action == "download/tiktok" ||
                          action == "download/navidrome";
        Json body = url_action
                        ? Json::objectOf({
                              {"url", Json(query)},
                              {"requested_by", Json(requested_by)},
                          })
                        : Json::objectOf({
                              {"query", Json(query)},
                              {"requested_by", Json(requested_by)},
                          });
        IpcResult r = ipc_.post(action, body, 120);
        if (!r.ok) {
            if (isNotAvailableYet(r.error_message)) {
                // Still unavailable: non-alert toast, the card and
                // its Check Again button stay for the next tap.
                answerCb(cq, ui_texts::kToastDlStillProcessing);
                return;
            }
            answerCb(cq, r.error_message, true);
            editCbCard(cq, ui_texts::dlFailedText(r.error_message),
                       InlineKeyboard{});
            return;
        }
        const Json* oversize = r.data.find("oversize");
        if (oversize && oversize->asBool()) {
            answerCb(cq, "That file is over the 50 MB send cap — not "
                         "sent. There is no large-file send yet.",
                     true);
            editCbCard(cq, "That file is over the 50 MB send cap — not "
                           "sent. There is no large-file send yet.",
                       InlineKeyboard{});
            return;
        }
        const Json* track = r.data.find("track");
        const Json* path = r.data.find("file_path");
        std::string file_path = path ? path->asString() : "";
        std::string title =
            track && track->find("title") ? track->find("title")->asString()
                                          : query;
        std::string artist =
            track && track->find("artist")
                ? track->find("artist")->asString()
                : "";
        if (!file_path.empty() && std::filesystem::exists(file_path)) {
            std::string err;
            int64_t sent_id = tg_.sendAudioFile(
                cq.chat_id, file_path,
                audioCaption(track, file_path, title, artist,
                             bot_username_),
                &err);
            if (track && sent_id > 0)
                captureFileId(cq.chat_id, sent_id, *track, cq.from.id,
                              file_path);
            if (sent_id < 0) {
                answerCb(cq, err, true);
                editCbCard(cq, ui_texts::dlFailedText(err),
                           InlineKeyboard{});
                return;
            }
        }
        // Success replaces the failure card.
        store_.del("dlretry:" + run_id);
        answerCb(cq, ui_texts::kDlSuccess);
        std::string text = ui_texts::kDlSuccess;
        if (track) text += " " + fmtTrack(*track);
        editCbCard(cq, text, InlineKeyboard{});
        return;
    }
    if (verb == "zip" || verb == "1by1") {
        auto pick = store_.get("dlpick:" + run_id);
        if (!pick) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        std::string url = pick->substr(0, pick->find('\n'));
        int64_t chat_id = cq.chat_id;
        size_t nl = pick->find('\n');
        if (nl != std::string::npos) {
            try {
                chat_id = std::stoll(pick->substr(nl + 1));
            } catch (...) {
            }
        }
        if (chat_id != cq.chat_id) {
            answerCb(cq, ui_texts::kToastDlWrongChat, true);
            return;
        }
        store_.del("dlpick:" + run_id);
        answerCb(cq, ui_texts::kDlFetching);
        std::string mode = verb == "zip" ? "zip" : "files";
        // Collection card first (lemonic albumMessage /
        // playlistMessage): spotify.collection gives the name, kind
        // and track count; the card carries the cover and one
        // "Download N songs" button that starts the bulk download.
        // When the metadata call fails (e.g. no Spotify
        // credentials) deliver directly, exactly as before.
        IpcResult col = ipc_.post(
            "spotify.collection",
            Json::objectOf({{"url", Json(url)},
                            {"requested_by", Json(cq.from.id)}}),
            30);
        int total = 0;
        std::string kind;
        std::string name;
        std::string cover;
        if (col.ok) {
            if (const Json* t = col.data.find("total"))
                total = static_cast<int>(t->asInt());
            if (const Json* tr = col.data.find("tracks")) {
                if (total <= 0)
                    total = static_cast<int>(tr->size());
                if (!tr->asArray().empty()) {
                    const Json& first = tr->asArray()[0];
                    if (const Json* th = first.find("thumbnail"))
                        cover = th->asString();
                }
            }
            if (const Json* k = col.data.find("kind"))
                kind = k->asString();
            if (const Json* n = col.data.find("name"))
                name = n->asString();
        }
        if (col.ok && total > 0) {
            if (kind.empty())
                kind = url.find("/album/") != std::string::npos ||
                               url.find(":album:") != std::string::npos
                           ? "album"
                           : "playlist";
            if (name.empty()) name = "Spotify " + kind;
            store_.set("dlgo:" + run_id,
                       url + "\n" + std::to_string(chat_id) + "\n" + mode);
            std::string text =
                ui_texts::collectionCardText(kind, name, total);
            InlineKeyboard kb =
                ui_texts::dlCollectionCardKeyboard(run_id, total);
            std::string photo = effectiveThumb(chat_id, cover);
            // Retire the picker message, then send the collection
            // card (photo when a cover or a configured default
            // exists, text otherwise).
            editCbCard(cq, "Fetching collection...", InlineKeyboard{});
            std::string err;
            if (!photo.empty()) {
                if (tg_.sendPhoto(chat_id, photo, text, kb, &err) < 0)
                    tg_.sendMessageHtml(chat_id, text, kb, 0, &err);
            } else {
                tg_.sendMessageHtml(chat_id, text, kb, 0, &err);
            }
            return;
        }
        deliverSpotifyCollection(cq, url, mode);
        return;
    }
    auto run = store_.get("dlrun:" + run_id);
    if (verb == "cancel") {
        if (!run) {
            answerCb(cq, ui_texts::kToastDlNothingToCancel);
            return;
        }
        // Only the chat that requested the download may cancel it
        // (same guard as the zip/1by1 branch below). The run value
        // is "<path|pending>\n<chat_id>"; a value with no parsable
        // chat does not block the cancel.
        size_t nl = run->find('\n');
        if (nl != std::string::npos) {
            try {
                if (std::stoll(run->substr(nl + 1)) != cq.chat_id) {
                    answerCb(cq, ui_texts::kToastDlWrongChat, true);
                    return;
                }
            } catch (...) {
            }
        }
        // download.cancel by client_run_id (port group A item 5):
        // the download body now carries this same run_id, so the
        // backend resolves it to exactly this run — cancelling one
        // download no longer kills every live download in the chat
        // (Yukki download.go cancels the one session). The per-chat
        // download.cancel_chat stays as the fallback for runs
        // started before the alias existed / by other paths.
        IpcResult r = ipc_.post(
            "download.cancel",
            Json::objectOf({{"run_id", Json(run_id)},
                            {"chat_id", Json(cq.chat_id)}}),
            30);
        // Unknown client id answers 404 (run started by a path
        // that never sent the alias): fall back to per-chat. A
        // found-but-finished run answers ok/cancelled:false and
        // must NOT fall back — that would cancel other downloads.
        if (!r.ok) {
            r = ipc_.post(
                "download.cancel_chat",
                Json::objectOf({{"chat_id", Json(cq.chat_id)}}), 30);
        }
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        store_.del("dlrun:" + run_id);
        bool cancelled = true;
        if (const Json* c = r.data.find("cancelled"))
            cancelled = c->asBool();
        if (cancelled) {
            answerCb(cq, ui_texts::kToastDlCancelled);
            // Retire the progress message the button sits on so the
            // dead Cancel button does not linger.
            editCbCard(cq, ui_texts::kToastDlCancelled, InlineKeyboard{});
        } else {
            answerCb(cq, ui_texts::kToastDlNothingToCancel);
        }
        return;
    }
    if (verb == "fx") {
        if (parts.size() < 5) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        if (!run) {
            answerCb(cq, ui_texts::kToastDlNothingToCancel);
            return;
        }
        std::string effect = parts[4];
        std::string fx_effect;
        if (effect == "orig") fx_effect = "original";
        else if (effect == "slow") fx_effect = "slow-reverb";
        else if (effect == "nightcore") fx_effect = "nightcore";
        else if (effect == "bass") fx_effect = "bass-boost";
        else if (effect == "8d") fx_effect = "8d";
        else {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        // dlrun value: "<file_path>\n<chat_id>".
        std::string input_path = run->substr(0, run->find('\n'));
        answerCb(cq, ui_texts::kDlFxApplying);
        IpcResult r = ipc_.post("fx",
                                Json::objectOf({
                                    {"effect", Json(fx_effect)},
                                    {"input_path", Json(input_path)},
                                    {"requested_by", Json(cq.from.id)},
                                }),
                                120);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        const Json* out = r.data.find("output_path");
        std::string out_path = out ? out->asString() : "";
        if (out_path.empty()) {
            answerCb(cq, ui_texts::kToastFeatureUnavailable, true);
            return;
        }
        // §7.8 / §10-D16 (Phase 5: the DSP is live). fx.apply
        // answers one of three ways, and the file at output_path
        // is sent ONLY in the third:
        //   - live_applied:true — the effect was applied live to
        //     the voice-chat stream (applied:true). No file was
        //     written: output_path is the unprocessed input and
        //     must never be sent as processed audio.
        //   - applied:false — no live stream to apply to; the
        //     effect is recorded for the next track. The file is
        //     unprocessed: say so honestly instead of sending it.
        //   - applied:true, live_applied absent/false — `original`
        //     only (a no-op by definition): the input file IS the
        //     output, so sending it is correct.
        // `applied` absent is treated as false — only an explicit
        // true means the effect is in force somewhere.
        bool applied = false;
        if (const Json* a = r.data.find("applied")) applied = a->asBool();
        bool live_applied = false;
        if (const Json* l = r.data.find("live_applied")) live_applied = l->asBool();
        if (live_applied) {
            answerCb(cq, fx_effect + " applied live to the voice chat.",
                     true);
            return;
        }
        if (!applied) {
            answerCb(cq, fx_effect +
                             " recorded for the next track. The file "
                             "is unprocessed, so nothing was sent.",
                     true);
            return;
        }
        std::string err;
        if (tg_.sendAudioFile(cq.chat_id, out_path, "", &err) < 0)
            answerCb(cq, err, true);
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::cbBcast(const TgCallbackQuery& cq) {
    // pl:bcast:cancel — owner-only; sets the flag the fan-out loop
    // checks between targets. pl:bcast:cleanup — owner-only;
    // deletes the delivered copies of the last broadcast
    // (TgMusicBot broadcast cleanup, port group A item 6).
    if (!isOwner(cq.from.id)) {
        answerCb(cq, ui_texts::kDenyOwner, true);
        return;
    }
    if (cq.data == ui_texts::kCbBcastCleanup) {
        auto record = store_.get("bcast_sent");
        if (!record || record->empty()) {
            answerCb(cq, "No broadcast copies to delete.", true);
            return;
        }
        int deleted = 0, failed = 0;
        std::istringstream lines(*record);
        std::string line;
        while (std::getline(lines, line)) {
            size_t colon = line.find(':');
            if (colon == std::string::npos) continue;
            try {
                int64_t chat = std::stoll(line.substr(0, colon));
                int64_t msg = std::stoll(line.substr(colon + 1));
                if (tg_.deleteMessage(chat, msg))
                    ++deleted;
                else
                    ++failed;
            } catch (...) {
                ++failed;
            }
            std::this_thread::sleep_for(std::chrono::milliseconds(200));
        }
        store_.del("bcast_sent");
        answerCb(cq, "Deleted " + std::to_string(deleted) +
                         " broadcast copies" +
                         (failed ? " (" + std::to_string(failed) +
                                       " could not be deleted)."
                                 : "."),
                 failed > 0);
        if (cq.has_message) {
            std::string err;
            tg_.editMessageReplyMarkup(cq.chat_id, cq.message_id,
                                       InlineKeyboard{}, &err);
        }
        return;
    }
    if (!bcast_running_.load()) {
        answerCb(cq, ui_texts::kBcastCancelled);
        return;
    }
    bcast_cancel_.store(true);
    answerCb(cq, ui_texts::kBcastCancelOk);
}

void Dispatcher::cbAuth(const TgCallbackQuery& cq,
                        const std::vector<std::string>& parts) {
    // pl:auth:del:<chat_id>:<user_id> — revoke one authorized user
    // from the /authlist card. Admin-only.
    if (parts.size() < 5 || parts[2] != "del") {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    int64_t chat_id = 0;
    int64_t user_id = 0;
    try {
        chat_id = std::stoll(parts[3]);
        user_id = std::stoll(parts[4]);
    } catch (...) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (!isSudo(cq.from.id) && !isChatAdmin(chat_id, cq.from.id)) {
        answerCb(cq, ui_texts::kDenyAdminCb, true);
        return;
    }
    store_.srem("auth:" + std::to_string(chat_id),
                std::to_string(user_id));
    answerCb(cq, ui_texts::kToastAuthRevoked);
    // Re-render the auth list in place. Names resolve best-effort
    // (getUserMention falls back to the bare id); the limit shown is
    // kAuthMaxUsers (25, the ArcMusic/TinaMusic/YukkiMusic-Go
    // MAX_AUTH_USERS default).
    auto members = store_.smembers("auth:" + std::to_string(chat_id));
    std::vector<std::pair<std::string, int64_t>> users;
    for (const auto& m : members) {
        try {
            int64_t id = std::stoll(m);
            users.emplace_back(tg_.getUserMention(id), id);
        } catch (...) {
        }
    }
    editCbCard(cq, ui_texts::authlistText(
                       users, static_cast<int>(kAuthMaxUsers)),
               ui_texts::authlistKeyboard(chat_id, users));
}

void Dispatcher::cbSearch(const TgCallbackQuery& cq,
                          const std::vector<std::string>& parts) {
    // pl:search:<n>:<req_user_id>:<track_id> — pick result n.
    // pl:search:page:<req_user_id>:<page>:<hash> — next/previous page.
    if (parts.size() < 3) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (parts[2] == "page") {
        if (parts.size() < 6) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        int64_t req_user = 0;
        int page = 0;
        try {
            req_user = std::stoll(parts[3]);
            page = std::stoi(parts[4]);
        } catch (...) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        if (cq.from.id != req_user) {
            answerCb(cq, ui_texts::kToastNotAllowed, true);
            return;
        }
        std::string query;
        Json results;
        if (!loadSearchSession(req_user, query, results) ||
            ui_texts::queryHash(query) != parts[5]) {
            answerCb(cq, ui_texts::kToastExpired, true);
            return;
        }
        int total_pages =
            static_cast<int>((results.size() + 9) / 10);
        if (page < 1 || page > total_pages) {
            answerCb(cq, ui_texts::kSearchNoMore, true);
            return;
        }
        answerCb(cq, "");
        // beetube paginate_purge_old: delete the old page message
        // and send the new page fresh, easing chat scrolling.
        // Off: edit in place as before.
        if (cq.chat_id < 0 && cq.has_message &&
            settingsFor(cq.chat_id).paginate_purge_old) {
            CommandContext pctx;
            pctx.message.chat.id = cq.chat_id;
            pctx.message.from = cq.from;
            int64_t fresh = replyKb(
                pctx, searchResultsText(query, results, page),
                searchResultsKeyboard(req_user, query, results, page));
            if (fresh > 0) {
                tg_.deleteMessage(cq.chat_id, cq.message_id);
                storeSearchSession(req_user, query, results, fresh);
                return;
            }
        }
        editCbCard(cq, searchResultsText(query, results, page),
                   searchResultsKeyboard(req_user, query, results, page));
        return;
    }
    // Typed collections + genre (port group C):
    // pl:search:col|dlall|playall:<kind>:<id>:<uid>
    // pl:search:genre:<genre_id>:<uid>
    if (parts[2] == "col" || parts[2] == "dlall" ||
        parts[2] == "playall") {
        if (parts.size() < 6) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        int64_t req_user = 0;
        try {
            req_user = std::stoll(parts[5]);
        } catch (...) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        if (cq.from.id != req_user) {
            answerCb(cq, ui_texts::kToastNotAllowed, true);
            return;
        }
        const std::string& kind = parts[3];
        const std::string& cid = parts[4];
        if (kind != "album" && kind != "playlist" &&
            kind != "artist") {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        if (parts[2] == "col") {
            renderCollectionCard(cq, kind, cid);
            return;
        }
        if (parts[2] == "dlall") {
            answerCb(cq, "Downloading…");
            deliverDeezerCollection(cq, kind, cid, "zip");
            return;
        }
        // playall: group voice chat only.
        if (cq.chat_id >= 0) {
            answerCb(cq,
                     "Play all needs a group voice chat — or use "
                     "Download all here.",
                     true);
            return;
        }
        Json body = Json::objectOf({
            {"type", Json("collection")},
            {"kind", Json(kind)},
            {"id", Json(cid)},
            {"query", Json("")},
            {"limit", Json(static_cast<int64_t>(50))},
        });
        IpcResult r = ipc_.post("search", body, 20);
        const Json* results = r.ok ? r.data.find("results") : nullptr;
        if (!results || results->size() == 0) {
            answerCb(cq,
                     r.ok ? ui_texts::kSearchNoResults
                          : r.error_message,
                     true);
            return;
        }
        CommandContext pctx;
        pctx.message.chat.id = cq.chat_id;
        pctx.message.from = cq.from;
        pctx.command = "play";
        const Json& first = results->asArray()[0];
        pctx.args = first.find("url") ? first.find("url")->asString()
                                      : "";
        if (pctx.args.empty() && first.find("title"))
            pctx.args = first.find("title")->asString();
        onPlay(pctx);
        int queued = 0;
        for (size_t i = 1; i < results->size(); ++i) {
            Json add = Json::objectOf({
                {"chat_id", Json(cq.chat_id)},
                {"action", Json("add")},
                {"track", results->asArray()[i]},
                {"requested_by", Json(cq.from.id)},
            });
            if (vcCall(pctx, "queue", add).ok) ++queued;
        }
        answerCb(cq, "Playing first track, queued " +
                         std::to_string(queued) + " more.");
        return;
    }
    if (parts[2] == "genre") {
        if (parts.size() < 5) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        int64_t genre_id = 0;
        int64_t req_user = 0;
        try {
            genre_id = std::stoll(parts[3]);
            req_user = std::stoll(parts[4]);
        } catch (...) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        if (cq.from.id != req_user) {
            answerCb(cq, ui_texts::kToastNotAllowed, true);
            return;
        }
        Json body = Json::objectOf({
            {"type", Json("genre")},
            {"genre_id", Json(genre_id)},
            {"query", Json("")},
            {"limit", Json(static_cast<int64_t>(20))},
        });
        IpcResult r = ipc_.post("search", body, 20);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        const Json* results = r.data.find("results");
        if (!results || results->size() == 0) {
            answerCb(cq, ui_texts::kSearchNoResults, true);
            return;
        }
        std::string title = "Genre top tracks";
        int total_pages =
            static_cast<int>((results->size() + 9) / 10);
        (void)total_pages;
        storeSearchSession(req_user, title, *results, cq.message_id);
        if (cq.has_message) {
            editCbCard(cq, searchResultsText(title, *results, 1),
                       searchResultsKeyboard(req_user, title,
                                             *results, 1));
        } else {
            CommandContext gctx;
            gctx.message.chat.id = cq.chat_id;
            gctx.message.from = cq.from;
            int64_t msg = replyKb(
                gctx, searchResultsText(title, *results, 1),
                searchResultsKeyboard(req_user, title, *results, 1));
            if (msg > 0)
                storeSearchSession(req_user, title, *results, msg);
        }
        answerCb(cq, "");
        return;
    }
    // Pick: pl:search:<n>:<req_user_id>:<track_id>
    if (parts.size() < 5) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    int n = 0;
    int64_t req_user = 0;
    try {
        n = std::stoi(parts[2]);
        req_user = std::stoll(parts[3]);
    } catch (...) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (cq.from.id != req_user) {
        answerCb(cq, ui_texts::kToastNotAllowed, true);
        return;
    }
    std::string query;
    Json results;
    if (!loadSearchSession(req_user, query, results)) {
        answerCb(cq, ui_texts::kToastExpired, true);
        editCbCard(cq, ui_texts::kSearchExpired, InlineKeyboard{});
        return;
    }
    if (n < 1 || n > static_cast<int>(results.size())) {
        answerCb(cq, ui_texts::kToastInvalidRequest, true);
        return;
    }
    const Json& t = results.asArray()[static_cast<size_t>(n) - 1];
    std::string id = t.find("id") ? t.find("id")->asString() : "";
    // The button carries the queue token, not the raw id (§1).
    if (!parts[4].empty() && ui_texts::trackToken(id) != parts[4]) {
        answerCb(cq, ui_texts::kToastExpired, true);
        editCbCard(cq, ui_texts::kSearchExpired, InlineKeyboard{});
        return;
    }
    std::string err;
    if (!playSearchPick(cq, req_user, n, err)) {
        answerCb(cq,
                 err == "expired" ? ui_texts::kToastExpired
                                  : ui_texts::kToastInvalidRequest,
                 true);
        if (err == "expired")
            editCbCard(cq, ui_texts::kSearchExpired, InlineKeyboard{});
        return;
    }
    answerCb(cq, ui_texts::kSearchSuccessToast);
}

// /request <query>, /vote <query>: open a queue vote. The
// requester's own approve counts first; the card carries
// Approve/Decline buttons until approvals or declines reach
// the backend threshold. Open state lives expiring in the
// store (30 min) keyed by chat + track token; a duplicate
// request for the same track coalesces onto the open vote.
void Dispatcher::onRequestVote(const CommandContext& ctx) {
    std::string query = trim(ctx.args);
    if (query.empty()) {
        reply(ctx, "Usage: /request <song name> — opens a vote to "
                   "add it to the queue.");
        return;
    }
    IpcResult sr = ipc_.post("search",
                             Json::objectOf({
                                 {"query", Json(query)},
                                 {"source", Json("all")},
                                 {"limit", Json(static_cast<int64_t>(1))},
                             }),
                             20);
    if (!sr.ok) {
        replyError(ctx, sr);
        return;
    }
    const Json* results = sr.data.find("results");
    if (!results || results->size() == 0) {
        replyHtml(ctx, ui_texts::kSearchNoResults);
        return;
    }
    Json track = results->asArray()[0];
    std::string track_id =
        track.find("id") ? track.find("id")->asString() : "";
    std::string title =
        track.find("title") ? track.find("title")->asString() : query;
    int64_t chat_id = vcTarget(ctx);
    std::string key = "vote:" + std::to_string(chat_id) + ":" +
                      ui_texts::trackToken(track_id);
    {
        std::lock_guard<std::mutex> lk(vote_mu_);
        if (store_.getExpiring(key)) {
            reply(ctx, "\"" + title +
                           "\" is already up for vote in this chat.");
            return;
        }
    }
    // Requester's approve is the first vote (backend queue.vote
    // owns tallies + threshold queueing).
    IpcResult r = ipc_.post("vote",
                            Json::objectOf({
                                {"chat_id", Json(chat_id)},
                                {"track", track},
                                {"vote", Json("approve")},
                                {"voter_id", Json(ctx.message.from.id)},
                            }),
                            15);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    int64_t approvals =
        r.data.find("approvals") ? r.data.find("approvals")->asInt() : 1;
    int64_t declines =
        r.data.find("declines") ? r.data.find("declines")->asInt() : 0;
    int64_t threshold =
        r.data.find("threshold") ? r.data.find("threshold")->asInt() : 3;
    bool queued = r.data.find("queued") && r.data.find("queued")->asBool();
    if (queued) {
        reply(ctx, "\"" + title + "\" reached the vote threshold "
                                  "and was added to the queue.");
        return;
    }
    Json state = Json::objectOf({
        {"chat_id", Json(chat_id)},
        {"requester_id", Json(ctx.message.from.id)},
        {"requester_name", Json(displayName(ctx.message.from))},
        {"track", track},
    });
    {
        std::lock_guard<std::mutex> lk(vote_mu_);
        if (store_.getExpiring(key)) {
            reply(ctx, "\"" + title +
                           "\" is already up for vote in this chat.");
            return;
        }
        store_.setExpiring(key, state.dump(), 1800);
    }
    InlineKeyboard kb = {{
        InlineButton::callback("Approve",
                               ui_texts::cbVote("approve", track_id)),
        InlineButton::callback("Decline",
                               ui_texts::cbVote("decline", track_id)),
    }};
    replyKb(ctx,
            ui_texts::voteOpenText(
                ui_texts::htmlEscape(displayName(ctx.message.from)),
                ui_texts::htmlEscape(title), approvals, declines,
                threshold),
            kb);
}

void Dispatcher::cbVote(const TgCallbackQuery& cq,
                        const std::vector<std::string>& parts) {
    // pl:vote:<approve|decline>:<track token>. Open state:
    // vote:<chat>:<token> (expiring JSON with the track +
    // requester). vote_mu_ makes the claim atomic: exactly one
    // callback decides the vote; the loser sees it closed.
    // Backend queue.vote owns tallies; approvals reaching the
    // threshold queue the track there, declines reaching it
    // close the vote here. The requester is notified by DM
    // either way.
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verdict = parts[2];
    const std::string& token = parts[3];
    if (verdict != "approve" && verdict != "decline") {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    std::string key =
        "vote:" + std::to_string(cq.chat_id) + ":" + token;
    std::lock_guard<std::mutex> lk(vote_mu_);
    auto raw = store_.getExpiring(key);
    if (!raw) {
        answerCb(cq, "This vote is closed or expired.", true);
        return;
    }
    Json state;
    try {
        state = Json::parse(*raw);
    } catch (...) {
        store_.del(key);
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const Json* track = state.find("track");
    if (!track) {
        store_.del(key);
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    std::string title =
        track->find("title") ? track->find("title")->asString() : "";
    int64_t requester = state.find("requester_id")
                            ? state.find("requester_id")->asInt()
                            : 0;
    std::string requester_name = state.find("requester_name")
                                     ? state.find("requester_name")
                                           ->asString()
                                     : "";
    IpcResult r = ipc_.post("vote",
                            Json::objectOf({
                                {"chat_id", Json(cq.chat_id)},
                                {"track", *track},
                                {"vote", Json(verdict)},
                                {"voter_id", Json(cq.from.id)},
                            }),
                            15);
    if (!r.ok) {
        // Keep the vote open for a retry; say so honestly.
        answerCb(cq, ui_texts::voteQueueFailText(r.error_message),
                 true);
        return;
    }
    int64_t approvals =
        r.data.find("approvals") ? r.data.find("approvals")->asInt() : 0;
    int64_t declines =
        r.data.find("declines") ? r.data.find("declines")->asInt() : 0;
    int64_t threshold =
        r.data.find("threshold") ? r.data.find("threshold")->asInt() : 3;
    bool queued = r.data.find("queued") && r.data.find("queued")->asBool();
    auto notify = [&](const std::string& text) {
        if (requester != 0 && requester != cq.from.id) {
            std::string err;
            tg_.sendMessageHtml(requester, text, InlineKeyboard{}, 0,
                                &err);
        }
    };
    if (queued) {
        store_.del(key);  // atomic claim under vote_mu_
        editCbCard(cq,
                   ui_texts::voteAcceptedText(
                       ui_texts::htmlEscape(displayName(cq.from)),
                       ui_texts::htmlEscape(title)),
                   InlineKeyboard{});
        notify("Your request \"" + ui_texts::htmlEscape(title) +
               "\" reached the vote threshold and was added to "
               "the queue.");
        answerCb(cq, ui_texts::kToastVoteRecorded);
        return;
    }
    if (declines >= threshold) {
        store_.del(key);
        editCbCard(cq,
                   ui_texts::voteDeclinedText(
                       ui_texts::htmlEscape(displayName(cq.from)),
                       ui_texts::htmlEscape(title)),
                   InlineKeyboard{});
        notify("Your request \"" + ui_texts::htmlEscape(title) +
               "\" was declined by vote.");
        answerCb(cq, ui_texts::kToastVoteRecorded);
        return;
    }
    std::string track_id =
        track->find("id") ? track->find("id")->asString() : "";
    InlineKeyboard kb = {{
        InlineButton::callback("Approve",
                               ui_texts::cbVote("approve", track_id)),
        InlineButton::callback("Decline",
                               ui_texts::cbVote("decline", track_id)),
    }};
    editCbCard(cq,
               ui_texts::voteOpenText(
                   ui_texts::htmlEscape(requester_name),
                   ui_texts::htmlEscape(title), approvals, declines,
                   threshold),
               kb);
    answerCb(cq, ui_texts::kToastVoteRecorded);
}

void Dispatcher::cbShare(const TgCallbackQuery& cq,
                         const std::vector<std::string>& parts) {
    // pl:share:mylink | pl:share:cancel
    // pl:share:feedback:<sender>:<msg>:<file_unique>
    // pl:share:report:<sender>:<msg>
    if (parts.size() < 3) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    if (verb == "mylink") {
        auto link = store_.get("sharelink:" + std::to_string(cq.from.id));
        if (!link) {
            answerCb(cq, ui_texts::kShareNoLink, true);
            return;
        }
        answerCb(cq, "");
        editCbCard(cq, *link, InlineKeyboard{});
        return;
    }
    if (verb == "cancel") {
        if (cq.has_message) tg_.deleteMessage(cq.chat_id, cq.message_id);
        answerCb(cq, "");
        return;
    }
    if (verb == "feedback") {
        if (parts.size() < 6) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        // Dedup + block gate (feel-me, item 26): already-sent
        // feedback answers "sent before" instead of re-opening
        // the prompt; a blocked pair cannot send feedback.
        if (parts[3] == std::to_string(cq.from.id)) {
            answerCb(cq, ui_texts::kShareSelf, true);
            return;
        }
        if (store_.sismember("sharehist",
                             "feedback:" +
                                 std::to_string(cq.from.id) + ":" +
                                 parts[3] + ":" + parts[4] + ":" +
                                 parts[5])) {
            answerCb(cq, ui_texts::kShareFeedbackAlready, true);
            return;
        }
        if (store_.sismember("shareblocked",
                             std::to_string(cq.from.id)) ||
            store_.sismember("shareblockpair",
                             parts[3] + ":" +
                                 std::to_string(cq.from.id))) {
            answerCb(cq, ui_texts::kShareFeedbackBlocked, true);
            return;
        }
        store_.setExpiring("sharefb:" + std::to_string(cq.from.id),
                   parts[3] + ":" + parts[4] + ":" + parts[5], 900);
        answerCb(cq, "");
        editCbCard(cq, ui_texts::kShareFeedbackPrompt, InlineKeyboard{});
        return;
    }
    if (verb == "report") {
        if (parts.size() < 5) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        // Report dedup + pair block (feel-me set_to_blacklist
        // unique-violation -> "already reported", item 26). The
        // legacy global shareblocked sadd stays, preserving the
        // existing product behaviour for older blocks.
        if (parts[3] == std::to_string(cq.from.id)) {
            answerCb(cq, ui_texts::kShareSelf, true);
            return;
        }
        std::string pair = std::to_string(cq.from.id) + ":" + parts[3];
        if (store_.sismember("shareblockpair", pair)) {
            answerCb(cq, ui_texts::kShareReportAlready, true);
            return;
        }
        store_.sadd("shareblockpair", pair);
        store_.sadd("sharehist", "report:" + pair + ":" + parts[4]);
        store_.sadd("shareblocked", parts[3]);
        answerCb(cq, ui_texts::kShareReported);
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::cbDel(const TgCallbackQuery& cq,
                       const std::vector<std::string>& parts) {
    // pl:del:yes:<id> / pl:del:no:<id> — the §25 delete confirm.
    // "yes" posts library.delete (Phase 3, OD-3) and deletes the
    // confirm card on success; a backend refusal is answered with
    // the backend's exact error instead of pretending.
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verdict = parts[2];
    if (verdict == "no") {
        answerCb(cq, ui_texts::kToastDelCancelled);
        if (cq.has_message) tg_.deleteMessage(cq.chat_id, cq.message_id);
        return;
    }
    if (verdict == "yes") {
        // Inline del buttons carry a short token (raw ids can
        // exceed 64 bytes); resolve it back to the track id.
        std::string track_id = parts[3];
        if (auto mapped = store_.get("deltok:" + track_id))
            track_id = *mapped;
        // library.delete (Phase 3, OD-3): {id} -> {deleted, id}.
        // Unknown id is a 404; the backend deletes the record AND
        // the file on disk when it has one.
        IpcResult r = ipc_.post("library.delete",
                                Json::objectOf({{"id", Json(track_id)}}),
                                30);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        bool deleted = true;
        if (const Json* d = r.data.find("deleted"))
            deleted = d->asBool();
        if (!deleted) {
            answerCb(cq, ui_texts::kToastDelNothing, true);
            return;
        }
        // Drop the file-id cache entry too (item 12/13).
        ipc_.post("cache.song.delete",
                  Json::objectOf({{"id", Json(track_id)}}), 10);
        store_.del("deltok:" + parts[3]);
        answerCb(cq, ui_texts::kToastDelDeleted);
        if (cq.has_message) tg_.deleteMessage(cq.chat_id, cq.message_id);
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::onSoulseekChat(const CommandContext& ctx) {
    // /chat [on|off|status] — Soulseek PM forwarding opt-in.
    std::string op = lowerStr(trim(ctx.args));
    if (op.empty()) op = "status";
    if (op != "on" && op != "off" && op != "status") {
        replyHtml(ctx, "Usage: <code>/chat on</code>, "
                       "<code>/chat off</code> or "
                       "<code>/chat status</code>.");
        return;
    }
    IpcResult r = ipc_.post(
        "soulseek.chat",
        Json::objectOf({{"user_id", Json(ctx.message.from.id)},
                        {"op", Json(op)}}),
        15);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* sub = r.data.find("subscribed");
    bool on = sub && sub->asBool();
    replyHtml(ctx,
              std::string("<b>Soulseek chat is ") +
                  (on ? "on" : "off") + ".</b>" +
                  (on ? "\nNew Soulseek private messages arrive "
                        "here. Reply to a forwarded message to "
                        "answer that peer."
                      : ""));
}

void Dispatcher::cbLossy(const TgCallbackQuery& cq,
                         const std::vector<std::string>& parts) {
    // pl:lossy:<accept|skip>:<id> — lossy re-encode prompt (§8).
    // "accept" takes the lossy fallback (delivers the stored file);
    // "skip" drops the download without delivering it.
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verdict = parts[2];
    const std::string& id = parts[3];
    if (verdict == "skip") {
        // dlrun value: "<file_path>\n<chat_id>[\n<artist>\n<title>]".
        std::string artist;
        std::string title;
        auto run = store_.get("dlrun:" + id);
        if (run) {
            size_t n1 = run->find('\n');
            size_t n2 = n1 == std::string::npos
                            ? std::string::npos
                            : run->find('\n', n1 + 1);
            size_t n3 = n2 == std::string::npos
                            ? std::string::npos
                            : run->find('\n', n2 + 1);
            if (n2 != std::string::npos)
                artist = n3 == std::string::npos
                             ? run->substr(n2 + 1)
                             : run->substr(n2 + 1, n3 - n2 - 1);
            if (n3 != std::string::npos) title = run->substr(n3 + 1);
        }
        store_.del("dlrun:" + id);
        store_.del("dllossy:" + id);
        answerCb(cq, artist.empty() && title.empty()
                         ? ui_texts::kToastLossySkipped
                         : ui_texts::lossySkippedText(artist, title));
        if (cq.has_message) tg_.deleteMessage(cq.chat_id, cq.message_id);
        return;
    }
    if (verdict == "accept") {
        // Lossy-gate retry shape: nothing was downloaded yet;
        // re-issue the Soulseek download accepting lossy.
        if (auto retry = store_.get("dllossy:" + id)) {
            store_.del("dllossy:" + id);
            std::vector<std::string> lines;
            size_t pos = 0;
            while (pos <= retry->size()) {
                size_t nl = retry->find('\n', pos);
                lines.push_back(retry->substr(
                    pos, nl == std::string::npos
                             ? std::string::npos
                             : nl - pos));
                if (nl == std::string::npos) break;
                pos = nl + 1;
            }
            std::string query = lines.size() > 0 ? lines[0] : "";
            int64_t chat_id = cq.chat_id;
            int64_t requester = cq.from.id;
            try {
                if (lines.size() > 1) chat_id = std::stoll(lines[1]);
                if (lines.size() > 2)
                    requester = std::stoll(lines[2]);
            } catch (...) {
            }
            answerCb(cq, "");
            std::string err;
            if (cq.has_message)
                tg_.editMessageText(chat_id, cq.message_id,
                                    ui_texts::kDlFetching,
                                    InlineKeyboard{}, &err);
            workers_.launch([this, query, chat_id, requester,
                         msg_id = cq.message_id] {
                Json body = Json::objectOf({
                    {"query", Json(query)},
                    {"accept_lossy", Json(true)},
                    {"chat_id", Json(chat_id)},
                    {"requested_by", Json(requester)},
                    {"client_run_id", Json(mintRunId())},
                });
                IpcResult r =
                    ipc_.post("download.soulseek", body, 300);
                std::lock_guard<std::mutex> lk(work_mu_);
                pending_work_.push_back([this, r, chat_id, msg_id] {
                    std::string err;
                    auto edit = [&](const std::string& text) {
                        if (msg_id > 0)
                            tg_.editMessageText(
                                chat_id, msg_id, text,
                                InlineKeyboard{}, &err);
                    };
                    if (!r.ok) {
                        edit(ui_texts::dlFailedText(
                            r.error_message));
                        return;
                    }
                    const Json* path = r.data.find("file_path");
                    std::string file_path =
                        path ? path->asString() : "";
                    const Json* over = r.data.find("oversize");
                    if (over && over->asBool()) {
                        edit("That file is over the 50 MB send "
                             "cap — not sent.");
                        return;
                    }
                    if (file_path.empty() ||
                        tg_.sendAudioFile(chat_id, file_path, "",
                                          &err) < 0) {
                        edit(ui_texts::dlFailedText(
                            err.empty() ? "no file delivered"
                                        : err));
                        return;
                    }
                    edit(ui_texts::kDlSuccess);
                });
            });
            return;
        }
        // Accept the lossy fallback: deliver the stored file as-is.
        auto run = store_.get("dlrun:" + id);
        if (!run) {
            answerCb(cq, ui_texts::kToastLossyExpired, true);
            return;
        }
        std::string file_path = run->substr(0, run->find('\n'));
        std::string err;
        answerCb(cq, "");
        if (tg_.sendAudioFile(cq.chat_id, file_path, "", &err) < 0) {
            answerCb(cq, err, true);
            return;
        }
        store_.del("dlrun:" + id);
        if (cq.has_message) tg_.deleteMessage(cq.chat_id, cq.message_id);
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::cbRestart(const TgCallbackQuery& cq,
                           const std::vector<std::string>& parts) {
    // pl:restart:<bot|replay>:<chat_id> — owner-only.
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (!isOwner(cq.from.id)) {
        answerCb(cq, ui_texts::kDenyOwner, true);
        return;
    }
    const std::string& what = parts[2];
    int64_t chat_id = 0;
    try {
        chat_id = std::stoll(parts[3]);
    } catch (...) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (what == "replay") {
        std::string err;
        if (!playerAction(chat_id, "replay", cq.from.id, &cq, err)) {
            answerCb(cq, err, true);
            return;
        }
        answerCb(cq, ui_texts::fmt(ui_texts::kToastReplayedBy,
                                   {{"user", displayName(cq.from)}}));
        refreshCard(cq, chat_id);
        return;
    }
    if (what == "bot") {
        answerCb(cq, ui_texts::kToastRestarting);
        std::exit(42);  // the supervisor restarts the core (onRestart)
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::cbDlset(const TgCallbackQuery& cq,
                         const std::vector<std::string>& parts) {
    // pl:dlset:of|uy|pt|fmt:<fmt>|uy:1|0|back — /download-settings
    // (per-user prefs in "dlset:<user>": format \n youtube \n template).
    if (parts.size() < 3) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    auto load = [&]() {
        std::string fmt = "mp3";
        std::string yt = "1";
        std::string tpl;
        auto v = store_.get("dlset:" + std::to_string(cq.from.id));
        if (v) {
            size_t n1 = v->find('\n');
            size_t n2 = n1 == std::string::npos
                            ? std::string::npos
                            : v->find('\n', n1 + 1);
            if (n1 != std::string::npos) {
                fmt = v->substr(0, n1);
                yt = n2 == std::string::npos
                         ? v->substr(n1 + 1)
                         : v->substr(n1 + 1, n2 - n1 - 1);
                if (n2 != std::string::npos) tpl = v->substr(n2 + 1);
            }
        }
        return std::tuple<std::string, std::string, std::string>(fmt, yt,
                                                                 tpl);
    };
    auto save = [&](const std::string& fmt, const std::string& yt,
                    const std::string& tpl) {
        // Backend first (download.prefs, step 7): the local dlset
        // copy is only a display cache. A backend refusal answers
        // honestly and keeps the old prefs everywhere.
        std::string prefs_err;
        if (!syncDownloadPrefs(cq.from.id, fmt, yt == "1", tpl,
                               prefs_err)) {
            answerCb(cq, "Could not save — " + prefs_err, true);
            return false;
        }
        store_.set("dlset:" + std::to_string(cq.from.id),
                   fmt + "\n" + yt + "\n" + tpl);
        return true;
    };
    const std::string& verb = parts[2];
    auto [fmt, yt, tpl] = load();
    if (verb == "of") {
        answerCb(cq, "");
        editCbCard(cq,
                   ui_texts::fmt(ui_texts::kDlSettingsFormat,
                                 {{"format", fmt}}),
                   ui_texts::dlSettingsFormatKeyboard());
        return;
    }
    if (verb == "uy" && parts.size() < 4) {
        answerCb(cq, "");
        editCbCard(cq,
                   ui_texts::fmt(ui_texts::kDlSettingsYoutube,
                                 {{"value", yt == "1" ? "True" : "False"}}),
                   ui_texts::dlSettingsYoutubeKeyboard());
        return;
    }
    if (verb == "uy" && parts.size() >= 4) {
        yt = parts[3] == "1" ? "1" : "0";
        if (!save(fmt, yt, tpl)) return;
        answerCb(cq, ui_texts::kSettingsUpdated);
        editCbCard(cq,
                   ui_texts::fmt(ui_texts::kDlSettingsYoutube,
                                 {{"value", yt == "1" ? "True" : "False"}}),
                   ui_texts::dlSettingsYoutubeKeyboard());
        return;
    }
    if (verb == "pt") {
        store_.setExpiring("dlset_tpl_pending:" + std::to_string(cq.from.id), "1", 900);
        answerCb(cq, "");
        editCbCard(cq, ui_texts::kDlSettingsTemplatePrompt,
                   InlineKeyboard{});
        return;
    }
    if (verb == "fmt") {
        if (parts.size() < 4) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        static const char* kFmts[] = {"mp3", "m4a", "flac",
                                      "opus", "ogg", "wav"};
        bool ok = false;
        for (const char* f : kFmts)
            if (parts[3] == f) ok = true;
        if (!ok) {
            answerCb(cq, ui_texts::kToastUnknownAction, true);
            return;
        }
        fmt = parts[3];
        if (!save(fmt, yt, tpl)) return;
        answerCb(cq, ui_texts::kSettingsUpdated);
        editCbCard(cq,
                   ui_texts::fmt(ui_texts::kDlSettingsFormat,
                                 {{"format", fmt}}),
                   ui_texts::dlSettingsFormatKeyboard());
        return;
    }
    if (verb == "back") {
        answerCb(cq, "");
        editCbCard(cq, ui_texts::kDlSettingsIndex,
                   ui_texts::dlSettingsIndexKeyboard());
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

void Dispatcher::cbSpotify(const TgCallbackQuery& cq,
                           const std::vector<std::string>& parts) {
    // pl:spotify:<verb>:<id> — companion cards owned by spotify-rust
    // (engines worker). `dislike` already has its IPC
    // (spotify.dislike); `details` / `analyze` route to the existing
    // spotify.details / spotify.analyze actions (§9-E8). Any other
    // verb still answers honestly (§7.5: never leave a callback
    // un-answered). The track id is rejoined from parts[3:] for
    // details/analyze — ids are opaque and a ':' inside one must not
    // truncate it (cbVote rule); `dislike` keeps its exact current
    // parsing (parts[3]) — it is Live and out of scope here.
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    if (verb == "dislike") {
        IpcResult r = ipc_.post("dislike",
                                Json::objectOf({
                                    {"user_id", Json(cq.from.id)},
                                    {"track_id", Json(parts[3])},
                                }),
                                15);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, ui_texts::kToastDisliked);
        return;
    }
    std::string track_id = parts[3];
    for (size_t i = 4; i < parts.size(); ++i) track_id += ":" + parts[i];
    if (verb == "details") {
        // GET /v1/spotify/details?user_id=&track_id= (§6.10, 10 s):
        // IpcClient::get translates the path to spotify.details and
        // carries the query params as the request payload.
        std::string path = "/v1/spotify/details?user_id=" +
                           std::to_string(cq.from.id) +
                           "&track_id=" + track_id;
        IpcResult r = ipc_.get(path, 10);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, "");
        InlineKeyboard kb = {{InlineButton::callback(
            "Analyze text", "pl:spotify:analyze:" + track_id)}};
        editCbCard(cq, spotifyDetailsText(r.data), kb);
        return;
    }
    if (verb == "analyze") {
        IpcResult r = ipc_.post("spotify.analyze",
                                Json::objectOf({
                                    {"user_id", Json(cq.from.id)},
                                    {"track_id", Json(track_id)},
                                }),
                                30);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, "");
        editCbCard(cq, spotifyAnalyzeText(r.data), InlineKeyboard{});
        return;
    }
    answerCb(cq, ui_texts::kToastFeatureUnavailable, true);
}


// --- TdLibTelegramSender ----------------------------------------------------
// The dispatcher's Telegram transport over the TDLib bot session
// (TdLibClient::call). Every method builds the TDLib request JSON and
// returns TDLib's exact error (code + message) on failure — nothing is
// faked, and a failed send is reported, never swallowed. All calls run
// on the thread that invokes the sender; the dispatcher guarantees
// that is the main thread (see dispatcher.hpp header note).

TdLibTelegramSender::TdLibTelegramSender(TdLibClient& bot,
                                         std::string data_dir,
                                         bool sender_is_bot)
    : bot_(bot),
      data_dir_(std::move(data_dir)),
      sender_is_bot_(sender_is_bot) {}

// parseTextEntities (HTML/Markdown) or a plain formattedText when
// parse_mode is empty. File-local so the static inlineResult helper
// can use it too; the member formattedText below delegates to it.
static Json tdFormattedText(TdLibClient& bot, const std::string& text,
                            const std::string& parse_mode,
                            std::string& error_out) {
    if (parse_mode.empty()) {
        return Json::objectOf({
            {"@type", Json("formattedText")},
            {"text", Json(text)},
        });
    }
    Json mode;
    if (parse_mode == "HTML") {
        mode = Json::objectOf({{"@type", Json("textParseModeHTML")}});
    } else if (parse_mode == "Markdown") {
        mode = Json::objectOf({
            {"@type", Json("textParseModeMarkdown")},
            {"version", Json(static_cast<int64_t>(2))},
        });
    } else {
        error_out = "unknown parse_mode \"" + parse_mode +
                    "\" (expected \"\", \"HTML\" or \"Markdown\")";
        return Json();
    }
    Json req = Json::objectOf({
        {"@type", Json("parseTextEntities")},
        {"text", Json(text)},
        {"parse_mode", mode},
    });
    // parseTextEntities is a local computation: 10 s is ample, and a
    // timeout is reported as a parse failure (nothing is sent).
    Json resp = bot.call(req, 10.0);
    if (resp.isNull()) {
        error_out = "parseTextEntities timed out";
        return Json();
    }
    if (TdLibClient::isError(resp)) {
        error_out = "parseTextEntities failed: " +
                    TdLibClient::errorMessage(resp);
        return Json();
    }
    return resp;  // parseTextEntities returns the formattedText object
}

Json TdLibTelegramSender::formattedText(const std::string& text,
                                        const std::string& parse_mode,
                                        std::string& error_out) {
    return tdFormattedText(bot_, text, parse_mode, error_out);
}

Json TdLibTelegramSender::inputMessageText(const std::string& text,
                                           const std::string& parse_mode,
                                           std::string& error_out) {
    Json ft = formattedText(text, parse_mode, error_out);
    if (ft.isNull()) return Json();
    return Json::objectOf({
        {"@type", Json("inputMessageText")},
        {"text", ft},
        {"disable_web_page_preview", Json(true)},
        {"clear_draft", Json(true)},
    });
}

// Keyboard serialisation is pure JSON in rich_message.hpp
// (rich::inlineKeyboardMarkupJson) so rich_test pins it without
// libtdjson; this is the production entry point.
Json TdLibTelegramSender::inlineMarkup(const InlineKeyboard& kb) {
    return rich::inlineKeyboardMarkupJson(kb);
}

Json TdLibTelegramSender::replyMarkup(const ReplyKeyboard& kb) {
    if (kb.rows.empty()) return Json(nullptr);
    Json::Array rows;
    for (const auto& row : kb.rows) {
        Json::Array buttons;
        for (const auto& label : row) {
            buttons.push_back(Json::objectOf({
                {"text", Json(label)},
                {"type", Json::objectOf(
                             {{"@type",
                               Json("keyboardButtonTypeText")}})},
            }));
        }
        rows.push_back(Json(buttons));
    }
    return Json::objectOf({
        {"@type", Json("replyMarkupShowKeyboard")},
        {"rows", Json(rows)},
        {"is_persistent", Json(true)},
        {"resize_keyboard", Json(kb.resize)},
        {"one_time", Json(kb.one_time)},
        {"is_personal", Json(true)},
    });
}

int64_t TdLibTelegramSender::sendWithContent(int64_t chat_id,
                                             const Json& content,
                                             const Json& reply_markup,
                                             int64_t reply_to,
                                             std::string* error_out) {
    if (content.isNull()) {
        if (error_out) *error_out = "could not build message content";
        return -1;
    }
    Json req = Json::objectOf({
        {"@type", Json("sendMessage")},
        {"chat_id", Json(chat_id)},
        {"reply_markup", reply_markup},
        {"input_message_content", content},
    });
    if (reply_to != 0) {
        req.set("reply_to", Json::objectOf({
            {"@type", Json("inputMessageReplyToMessage")},
            {"message_id", Json(reply_to)},
        }));
    }
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull()) {
        if (error_out) *error_out = "sendMessage timed out";
        return -1;
    }
    if (TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return -1;
    }
    // Real server id, not TDLib's temporary local id: placeholder
    // edits (ping/searching/now-playing) and scheduled deletes
    // target this id, and the temporary one 400s "Message not
    // found" live.
    return bot_.resolveSentMessageId(resp, 15.0, error_out);
}

bool TdLibTelegramSender::sendMessage(int64_t chat_id,
                                      const std::string& text,
                                      std::string& error_out) {
    return sendMessageId(chat_id, text, 0, &error_out) >= 0;
}

int64_t TdLibTelegramSender::sendClassicFallback(
    int64_t chat_id, const std::string& classic_html,
    const Json& reply_markup, int64_t reply_to,
    const std::string& rich_error, std::string* error_out) {
    std::cerr << "[rich] rich send failed in chat " << chat_id << ": "
              << rich_error << "; resending classic\n";
    std::string err;
    Json content = inputMessageText(classic_html, "HTML", err);
    if (content.isNull())
        content = inputMessageText(rich::stripRichHtml(classic_html), "",
                                   err);
    if (content.isNull()) {
        if (error_out)
            *error_out = "rich send failed (" + rich_error +
                         ") and classic fallback could not build: " + err;
        return -1;
    }
    return sendWithContent(chat_id, content, reply_markup, reply_to,
                           error_out);
}

int64_t TdLibTelegramSender::sendRichWithMarkup(
    int64_t chat_id, const rich::RichMessage& msg,
    const Json& reply_markup, int64_t reply_to,
    const std::string& classic_fallback, std::string* error_out) {
    std::string err;
    // Per-sender gate: Html source is bots-only; the assistant path
    // gets Blocks or the classic fallback, never Html (§4.7).
    Json content = msg.buildContentForSender(sender_is_bot_, &err);
    int64_t id = -1;
    if (!content.isNull())
        id = sendWithContent(chat_id, content, reply_markup, reply_to,
                             &err);
    if (id >= 0) return id;
    if (!classic_fallback.empty())
        return sendClassicFallback(chat_id, classic_fallback, reply_markup,
                                   reply_to, err, error_out);
    if (error_out) *error_out = err;
    return -1;
}

int64_t TdLibTelegramSender::sendMessageId(int64_t chat_id,
                                           const std::string& text,
                                           int64_t reply_to,
                                           std::string* error_out) {
    // Plain replies are Rich Messages now (blocks source — valid
    // for bot and assistant), classic plain text as fallback. This
    // one seam converts every reply() call site.
    return sendRichWithMarkup(chat_id, rich::plainTextMessage(text),
                              Json(nullptr), reply_to,
                              ui_texts::htmlEscape(text), error_out);
}

int64_t TdLibTelegramSender::sendPlainTextId(int64_t chat_id,
                                              const std::string& text,
                                              int64_t reply_to,
                                              std::string* error_out) {
    // Classic inputMessageText with empty parse mode:
    // formattedText carries the text and no entities at all.
    std::string err;
    Json content = inputMessageText(text, "", err);
    if (content.isNull()) {
        if (error_out) *error_out = err;
        return -1;
    }
    return sendWithContent(chat_id, content, Json(nullptr), reply_to,
                           error_out);
}

int64_t TdLibTelegramSender::sendRichMessage(
    int64_t chat_id, const rich::RichMessage& msg,
    const InlineKeyboard& kb, int64_t reply_to, std::string* error_out,
    const std::string& classic_fallback) {
    return sendRichWithMarkup(chat_id, msg, inlineMarkup(kb), reply_to,
                              classic_fallback, error_out);
}

int64_t TdLibTelegramSender::sendMessageHtml(int64_t chat_id,
                                             const std::string& text,
                                             const InlineKeyboard& kb,
                                             int64_t reply_to,
                                             std::string* error_out) {
    // Rich Message, not classic HTML: the text is validated against
    // the Rich HTML tag list by the engine and sent as
    // inputMessageRichMessage. That is what makes <h1>/<h2> (and
    // the rest of the Rich HTML vocabulary) sendable — the classic
    // parseTextEntities path rejected them with 400. On rich
    // failure the downgraded classic equivalent is resent.
    return sendRichWithMarkup(
        chat_id, rich::RichMessage::fromHtml(text), inlineMarkup(kb),
        reply_to, rich::downgradeRichHtmlForClassic(text), error_out);
}

int64_t TdLibTelegramSender::sendMessageReplyKb(int64_t chat_id,
                                                const std::string& text,
                                                const ReplyKeyboard& kb,
                                                int64_t reply_to,
                                                std::string* error_out) {
    return sendRichWithMarkup(
        chat_id, rich::RichMessage::fromHtml(text), replyMarkup(kb),
        reply_to, rich::downgradeRichHtmlForClassic(text), error_out);
}

int64_t TdLibTelegramSender::sendMessageRemoveKb(int64_t chat_id,
                                                 const std::string& text,
                                                 int64_t reply_to,
                                                 std::string* error_out) {
    Json markup = Json::objectOf({
        {"@type", Json("replyMarkupRemoveKeyboard")},
        {"is_personal", Json(true)},
    });
    return sendRichWithMarkup(
        chat_id, rich::RichMessage::fromHtml(text), markup, reply_to,
        rich::downgradeRichHtmlForClassic(text), error_out);
}

int64_t TdLibTelegramSender::sendRichMediaCaption(
    int64_t chat_id, const std::string& kind, const std::string& file,
    const std::string& caption_html, const InlineKeyboard& kb,
    std::string* error_out) {
    // Closest rich equivalent of a caption classic cannot carry:
    // media block + the caption as text blocks (heading lines stay
    // headings, other lines paragraphs; inline formatting/links in
    // the caption do not survive — the classic caption path below
    // remains the fallback when this send fails).
    rich::RichMessage card = rich::RichMessage::fromBlocks();
    std::string err;
    bool built = false;
    if (kind == "photo")
        built = card.photoBlock(file, rich::rtPlain(""), Json(), false,
                                &err);
    else if (kind == "audio")
        built = card.audioBlock(file, rich::rtPlain(""), Json(), &err);
    else
        built = card.documentBlock(file, rich::rtPlain(""), Json(), &err);
    std::string plain = rich::stripRichHtml(caption_html);
    if (built && !plain.empty()) {
        std::size_t i = 0;
        while (built && i <= plain.size()) {
            std::size_t nl = plain.find('\n', i);
            std::string line = plain.substr(
                i, nl == std::string::npos ? std::string::npos : nl - i);
            if (!line.empty())
                built = card.paragraph(rich::rtPlain(line), &err);
            if (nl == std::string::npos) break;
            i = nl + 1;
        }
    }
    if (!built) {
        if (error_out) *error_out = err;
        return -1;
    }
    return sendRichMessage(chat_id, card, kb, 0, error_out, "");
}

int64_t TdLibTelegramSender::sendPhoto(int64_t chat_id,
                                       const std::string& photo,
                                       const std::string& caption,
                                       const InlineKeyboard& kb,
                                       std::string* error_out) {
    std::string err;
    if (rich::hasRichOnlyMarkup(caption) &&
        rich::isUsableInputFile(photo)) {
        int64_t rich_id = sendRichMediaCaption(chat_id, "photo", photo,
                                               caption, kb, &err);
        if (rich_id >= 0) return rich_id;
        std::cerr << "[rich] photo rich equivalent failed in chat "
                  << chat_id << ": " << err
                  << "; sending classic photo caption\n";
        err.clear();
    }
    Json ft = formattedText(caption, "HTML", err);
    if (ft.isNull()) {
        // Captions are classic formattedText, not Rich Messages:
        // <h1>..<h6> are rejected. Downgrade headings to bold and
        // retry once so a rich-built caption still sends with its
        // photo instead of failing. Any other parse failure is
        // reported as-is.
        std::string downgraded =
            rich::downgradeHeadingsForClassic(caption);
        if (downgraded != caption) {
            std::cerr << "[tg] sendPhoto: caption has headings; "
                         "retrying with headings downgraded to bold\n";
            err.clear();
            ft = formattedText(downgraded, "HTML", err);
        }
        if (ft.isNull()) {
            if (error_out) *error_out = err;
            return -1;
        }
    }
    // inputMessagePhoto.photo is an inputPhoto object (td_api.tl),
    // not a bare InputFile: rich::inputPhotoJson builds the exact
    // shape, and refuses http(s) URLs upfront (they are not valid
    // inputFiles — the caller falls back to a text card).
    Json photo_obj = rich::inputPhotoJson(photo, &err);
    if (photo_obj.isNull()) {
        if (error_out) *error_out = err;
        return -1;
    }
    Json content = Json::objectOf({
        {"@type", Json("inputMessagePhoto")},
        {"photo", photo_obj},
        {"caption", ft},
    });
    return sendWithContent(chat_id, content, inlineMarkup(kb), 0, error_out);
}

bool TdLibTelegramSender::editRichMessage(int64_t chat_id,
                                          int64_t message_id,
                                          const rich::RichMessage& msg,
                                          const InlineKeyboard& kb,
                                          std::string* error_out) {
    std::string err;
    Json content = msg.buildContentForSender(sender_is_bot_, &err);
    if (content.isNull()) {
        if (error_out) *error_out = err;
        return false;
    }
    Json req = Json::objectOf({
        {"@type", Json("editMessageText")},
        {"chat_id", Json(chat_id)},
        {"message_id", Json(message_id)},
        {"reply_markup", inlineMarkup(kb)},
        {"input_message_content", content},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull()) {
        if (error_out) *error_out = "editRichMessage timed out";
        return false;
    }
    if (TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::editMessageText(int64_t chat_id,
                                          int64_t message_id,
                                          const std::string& text,
                                          const InlineKeyboard& kb,
                                          std::string* error_out) {
    auto tryEdit = [&](const Json& content, std::string& err) {
        Json req = Json::objectOf({
            {"@type", Json("editMessageText")},
            {"chat_id", Json(chat_id)},
            {"message_id", Json(message_id)},
            {"reply_markup", inlineMarkup(kb)},
            {"input_message_content", content},
        });
        Json resp = bot_.call(req, 30.0);
        if (resp.isNull()) {
            err = "editMessageText timed out";
            return false;
        }
        if (TdLibClient::isError(resp)) {
            err = TdLibClient::errorMessage(resp);
            return false;
        }
        return true;
    };
    std::string err;
    Json content = rich::RichMessage::fromHtml(text)
                       .buildContentForSender(sender_is_bot_, &err);
    if (!content.isNull() && tryEdit(content, err)) return true;
    // Rich edit failed: classic equivalent, logged. A rich bug
    // must not leave a stale card when a classic edit would land.
    std::cerr << "[rich] rich edit failed in chat " << chat_id << ": "
              << err << "; retrying classic edit\n";
    std::string classic_err;
    Json classic = inputMessageText(
        rich::downgradeRichHtmlForClassic(text), "HTML", classic_err);
    if (classic.isNull())
        classic = inputMessageText(rich::stripRichHtml(text), "",
                                   classic_err);
    if (!classic.isNull() && tryEdit(classic, classic_err)) return true;
    if (error_out)
        *error_out = "rich edit failed (" + err +
                     "); classic edit failed (" + classic_err + ")";
    return false;
}

bool TdLibTelegramSender::editMessageCaption(int64_t chat_id,
                                             int64_t message_id,
                                             const std::string& caption,
                                             const InlineKeyboard& kb,
                                             std::string* error_out) {
    std::string err;
    // An edit cannot turn a photo caption into a Rich Message, so
    // rich-only markup is downgraded to its classic equivalent.
    std::string cap = rich::hasRichOnlyMarkup(caption)
                          ? rich::downgradeRichHtmlForClassic(caption)
                          : caption;
    Json ft = formattedText(cap, "HTML", err);
    if (ft.isNull()) {
        // Same heading downgrade as sendPhoto: captions are classic
        // formattedText, so a rich-built caption retries bold.
        std::string downgraded =
            rich::downgradeHeadingsForClassic(cap);
        if (downgraded != cap) {
            std::cerr << "[tg] editMessageCaption: caption has "
                         "headings; retrying with headings downgraded "
                         "to bold\n";
            err.clear();
            ft = formattedText(downgraded, "HTML", err);
        }
        if (ft.isNull()) {
            if (error_out) *error_out = err;
            return false;
        }
    }
    Json req = Json::objectOf({
        {"@type", Json("editMessageCaption")},
        {"chat_id", Json(chat_id)},
        {"message_id", Json(message_id)},
        {"reply_markup", inlineMarkup(kb)},
        {"caption", ft},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull()) {
        if (error_out) *error_out = "editMessageCaption timed out";
        return false;
    }
    if (TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::editMessageReplyMarkup(int64_t chat_id,
                                                 int64_t message_id,
                                                 const InlineKeyboard& kb,
                                                 std::string* error_out) {
    Json req = Json::objectOf({
        {"@type", Json("editMessageReplyMarkup")},
        {"chat_id", Json(chat_id)},
        {"message_id", Json(message_id)},
        {"reply_markup", inlineMarkup(kb)},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull()) {
        if (error_out) *error_out = "editMessageReplyMarkup timed out";
        return false;
    }
    if (TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::answerCallbackQuery(
    const std::string& callback_query_id, const std::string& text,
    bool show_alert, int cache_time_sec, std::string* error_out) {
    Json resp = bot_.answerCallbackQuery(callback_query_id, text, show_alert,
                                         cache_time_sec);
    if (resp.isNull()) {
        if (error_out) *error_out = "answerCallbackQuery timed out";
        return false;
    }
    if (TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

// One Bot API-shaped InlineQueryResult -> its TDLib
// inputInlineQueryResult. Audio results keep their audio_url (a native
// TDLib field); the message sent on pick is the caption as
// inputMessageText — an audio URL is not a TDLib InputFile, so it
// cannot be the inputMessageAudio payload. Article results keep their
// message_text (plain, no parse mode — titles can contain '<' '>' '&').
Json TdLibTelegramSender::inlineResult(const Json& r, TdLibClient& bot) {
    const Json* type = r.find("type");
    std::string kind = type ? type->asString() : "";
    const Json* id = r.find("id");
    std::string rid = id ? id->asString() : "";
    const Json* title = r.find("title");
    std::string rtitle = title ? title->asString() : "";
    // reply_markup arrives in the Bot API shape
    // {inline_keyboard: [[{text, url|callback_data|copy_text}]]};
    // translate it through the same button builder as the live
    // keyboards. A copy button carries copy_text:{text} (or a plain
    // string); it produces no callback query.
    Json markup = Json(nullptr);
    if (const Json* rm = r.find("reply_markup")) {
        if (const Json* rows = rm->find("inline_keyboard")) {
            InlineKeyboard kb;
            for (const auto& row : rows->asArray()) {
                std::vector<InlineButton> brow;
                for (const auto& b : row.asArray()) {
                    const Json* bt = b.find("text");
                    std::string btext = bt ? bt->asString() : "";
                    InlineButton built;
                    bool have_built = false;
                    if (const Json* c = b.find("copy_text")) {
                        std::string copy;
                        if (c->isString()) copy = c->asString();
                        else if (const Json* t = c->find("text"))
                            copy = t->asString();
                        if (!copy.empty()) {
                            built = InlineButton::copy(btext, copy);
                            have_built = true;
                        }
                    } else if (const Json* u = b.find("url")) {
                        built = InlineButton::link(btext, u->asString());
                        have_built = true;
                    } else if (const Json* d = b.find("callback_data")) {
                        built = InlineButton::callback(btext,
                                                       d->asString());
                        have_built = true;
                    }
                    if (have_built) {
                        // Backend-supplied style/icon pass through;
                        // absent style resolves semantically.
                        if (const Json* st = b.find("style")) {
                            std::string v = st->asString();
                            if (v == "primary" ||
                                v == "buttonStylePrimary")
                                built.style = ButtonStyle::Primary;
                            else if (v == "danger" ||
                                     v == "buttonStyleDanger")
                                built.style = ButtonStyle::Danger;
                            else if (v == "success" ||
                                     v == "buttonStyleSuccess")
                                built.style = ButtonStyle::Success;
                            else if (v == "link" ||
                                     v == "buttonStyleLink")
                                built.style = ButtonStyle::Link;
                        }
                        if (const Json* ic =
                                b.find("icon_custom_emoji_id"))
                            built.icon_custom_emoji_id = ic->asInt();
                        brow.push_back(built);
                    }
                }
                kb.push_back(brow);
            }
            markup = inlineMarkup(kb);
        }
    }
    if (kind == "audio_cached") {
        // Cached audio (items 12/13): article result whose content
        // is inputMessageAudio with inputFileRemote — TDLib has no
        // cached-audio inline result type.
        const Json* fid = r.find("audio_file_id");
        const Json* perf = r.find("performer");
        const Json* dur = r.find("audio_duration");
        const Json* cap = r.find("caption");
        std::string caption = cap ? cap->asString() : rtitle;
        std::string err;
        Json ft = tdFormattedText(
            bot, rich::downgradeRichHtmlForClassic(caption), "HTML", err);
        if (ft.isNull())
            ft = tdFormattedText(bot, rich::stripRichHtml(caption), "",
                                 err);
        Json content = Json::objectOf({
            {"@type", Json("inputMessageAudio")},
            {"audio", Json::objectOf({
                {"@type", Json("inputFileRemote")},
                {"id", Json(fid ? fid->asString() : "")},
            })},
            {"duration", Json(dur ? dur->asInt()
                                  : static_cast<int64_t>(0))},
            {"title", Json(rtitle)},
            {"performer", Json(perf ? perf->asString() : "")},
            {"caption", ft},
        });
        return Json::objectOf({
            {"@type", Json("inputInlineQueryResultArticle")},
            {"id", Json(rid)},
            {"url", Json("")},
            {"title", Json(rtitle)},
            {"description", Json(perf ? perf->asString() : "")},
            {"thumbnail_url", Json("")},
            {"thumbnail_width", Json(static_cast<int64_t>(0))},
            {"thumbnail_height", Json(static_cast<int64_t>(0))},
            {"reply_markup", markup},
            {"input_message_content", content},
        });
    }
    if (kind == "audio") {
        const Json* stream = r.find("audio_url");
        const Json* perf = r.find("performer");
        const Json* dur = r.find("audio_duration");
        const Json* cap = r.find("caption");
        std::string caption = cap ? cap->asString() : rtitle;
        std::string err;
        // Inline-result message content stays classic (rich
        // content in inputInlineQueryResult is unverified against
        // the pinned schema — step 0); rich-only markup downgrades.
        Json ft = tdFormattedText(
            bot, rich::downgradeRichHtmlForClassic(caption), "HTML", err);
        if (ft.isNull())
            ft = tdFormattedText(bot, rich::stripRichHtml(caption), "",
                                 err);
        Json content = Json::objectOf({
            {"@type", Json("inputMessageText")},
            {"text", ft},
            {"disable_web_page_preview", Json(true)},
            {"clear_draft", Json(true)},
        });
        return Json::objectOf({
            {"@type", Json("inputInlineQueryResultAudio")},
            {"id", Json(rid)},
            {"title", Json(rtitle)},
            {"performer", Json(perf ? perf->asString() : "")},
            {"audio_url", Json(stream ? stream->asString() : "")},
            {"audio_duration",
             Json(dur ? dur->asInt() : static_cast<int64_t>(0))},
            {"reply_markup", markup},
            {"input_message_content", content},
        });
    }
    // Article (and anything unrecognised): message_text as plain text.
    std::string msg;
    if (const Json* imc = r.find("input_message_content")) {
        if (const Json* mt = imc->find("message_text"))
            msg = mt->asString();
    }
    if (msg.empty()) msg = rtitle;
    std::string err;
    Json ft = tdFormattedText(bot, msg, "", err);
    Json content = Json::objectOf({
        {"@type", Json("inputMessageText")},
        {"text", ft},
        {"disable_web_page_preview", Json(true)},
        {"clear_draft", Json(true)},
    });
    const Json* desc = r.find("description");
    const Json* thumb = r.find("thumb_url");
    return Json::objectOf({
        {"@type", Json("inputInlineQueryResultArticle")},
        {"id", Json(rid)},
        {"url", Json("")},
        {"title", Json(rtitle)},
        {"description", Json(desc ? desc->asString() : "")},
        {"thumbnail_url", Json(thumb ? thumb->asString() : "")},
        {"thumbnail_width", Json(static_cast<int64_t>(0))},
        {"thumbnail_height", Json(static_cast<int64_t>(0))},
        {"reply_markup", markup},
        {"input_message_content", content},
    });
}

bool TdLibTelegramSender::answerInlineQuery(
    const std::string& inline_query_id, const Json& results,
    int cache_time_sec, const std::string& switch_pm_text,
    const std::string& switch_pm_parameter, std::string* error_out) {
    return answerInlineQueryEx(inline_query_id, results, cache_time_sec,
                               false, switch_pm_text,
                               switch_pm_parameter, error_out);
}

bool TdLibTelegramSender::answerInlineQueryEx(
    const std::string& inline_query_id, const Json& results,
    int cache_time_sec, bool is_personal,
    const std::string& switch_pm_text,
    const std::string& switch_pm_parameter, std::string* error_out) {
    int64_t qid = 0;
    try {
        qid = std::stoll(inline_query_id);
    } catch (...) {
        if (error_out)
            *error_out = "inline_query_id is not numeric: " + inline_query_id;
        return false;
    }
    Json::Array out;
    if (results.isArray()) {
        for (const auto& r : results.asArray())
            out.push_back(inlineResult(r, bot_));
    }
    Json button = Json(nullptr);
    if (!switch_pm_text.empty()) {
        button = Json::objectOf({
            {"@type", Json("inlineQueryResultsButton")},
            {"text", Json(switch_pm_text)},
            {"type", Json::objectOf({
                {"@type", Json("inlineQueryResultsButtonTypeStartBot")},
                {"parameter", Json(switch_pm_parameter)},
            })},
        });
    }
    Json req = Json::objectOf({
        {"@type", Json("answerInlineQuery")},
        {"inline_query_id", Json(qid)},
        {"is_personal", Json(is_personal)},
        {"button", button},
        {"results", Json(out)},
        {"cache_time", Json(static_cast<int64_t>(cache_time_sec))},
        {"next_offset", Json("")},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull()) {
        if (error_out) *error_out = "answerInlineQuery timed out";
        return false;
    }
    if (TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::editInlineMessageAudio(
    const std::string& inline_message_id, const std::string& file_path,
    const std::string& title, const std::string& performer,
    int64_t duration_sec, const std::string& caption,
    const InlineKeyboard& kb, std::string* error_out) {
    // TDLib editInlineMessageMedia (Bot API editMessageMedia with
    // inline_message_id): the new content is a local audio upload.
    std::string err;
    Json ft = formattedText(caption, "HTML", err);
    if (ft.isNull()) ft = formattedText(caption, "", err);
    Json content = Json::objectOf({
        {"@type", Json("inputMessageAudio")},
        {"audio", Json::objectOf({
            {"@type", Json("inputFileLocal")},
            {"path", Json(file_path)},
        })},
        {"duration", Json(duration_sec)},
        {"title", Json(title)},
        {"performer", Json(performer)},
        {"caption", ft},
    });
    Json req = Json::objectOf({
        {"@type", Json("editInlineMessageMedia")},
        {"inline_message_id", Json(inline_message_id)},
        {"input_message_content", content},
        {"reply_markup", inlineMarkup(kb)},
    });
    // Local upload: give TDLib room like sendMessage does.
    Json resp = bot_.call(req, 300.0);
    if (resp.isNull()) {
        if (error_out) *error_out = "editInlineMessageMedia timed out";
        return false;
    }
    if (TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::downloadFile(const std::string& file_id,
                                       const std::string& dest_dir,
                                       std::string& saved_path_out,
                                       std::string& error_out) {
    // Resolve the remote id, then download synchronously: TDLib
    // blocks until the file is on disk (or fails). No 20 MB Bot API
    // cap — TDLib downloads any size.
    Json req = Json::objectOf({
        {"@type", Json("getRemoteFile")},
        {"remote_file_id", Json(file_id)},
        {"file_type", Json::objectOf({{"@type", Json("fileTypeNone")}})},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull()) {
        error_out = "getRemoteFile timed out for " + file_id;
        return false;
    }
    if (TdLibClient::isError(resp)) {
        error_out = "getRemoteFile failed: " +
                    TdLibClient::errorMessage(resp);
        return false;
    }
    const Json* fid = resp.find("id");
    if (!fid) {
        error_out = "getRemoteFile response has no file id";
        return false;
    }
    Json dl = Json::objectOf({
        {"@type", Json("downloadFile")},
        {"file_id", Json(fid->asInt())},
        {"priority", Json(static_cast<int64_t>(1))},
        {"offset", Json(static_cast<int64_t>(0))},
        {"limit", Json(static_cast<int64_t>(0))},
        {"synchronous", Json(true)},
    });
    Json done = bot_.call(dl, 300.0);
    if (done.isNull()) {
        error_out = "downloadFile timed out for " + file_id;
        return false;
    }
    if (TdLibClient::isError(done)) {
        error_out = "downloadFile failed: " +
                    TdLibClient::errorMessage(done);
        return false;
    }
    const Json* local = done.find("local");
    const Json* path = local ? local->find("path") : nullptr;
    if (!path || path->asString().empty()) {
        error_out = "downloadFile returned no local path for " + file_id;
        return false;
    }
    // Keep the old contract: the caller gets a path under dest_dir
    // named after the (sanitised) file id, extension from the TDLib
    // local path.
    std::string safe;
    for (char c : file_id) {
        if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
            (c >= '0' && c <= '9') || c == '-' || c == '_')
            safe += c;
        else
            safe += '_';
    }
    std::string ext;
    std::string local_path = path->asString();
    size_t dot = local_path.rfind('.');
    if (dot != std::string::npos) ext = local_path.substr(dot);
    std::error_code ec;
    std::filesystem::create_directories(dest_dir, ec);
    std::string dest = dest_dir + "/" + safe + ext;
    std::filesystem::copy_file(local_path, dest,
                               std::filesystem::copy_options::overwrite_existing,
                               ec);
    if (ec) {
        error_out = "could not copy downloaded file to " + dest + ": " +
                    ec.message();
        return false;
    }
    saved_path_out = dest;
    return true;
}

std::string TdLibTelegramSender::getChatMemberStatus(int64_t chat_id,
                                                     int64_t user_id) {
    Json req = Json::objectOf({
        {"@type", Json("getChatMember")},
        {"chat_id", Json(chat_id)},
        {"member_id", Json::objectOf({
            {"@type", Json("messageSenderUser")},
            {"user_id", Json(user_id)},
        })},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) return "";
    const Json* status = resp.find("status");
    if (!status) return "";
    const Json* type = status->find("@type");
    if (!type) return "";
    std::string t = type->asString();
    const std::string prefix = "chatMemberStatus";
    if (t.rfind(prefix, 0) == 0) t = t.substr(prefix.size());
    if (t == "Creator") return "creator";
    if (t == "Administrator") return "administrator";
    if (t == "Member") return "member";
    if (t == "Restricted") {
        const Json* im = status->find("is_member");
        return (im && im->asBool()) ? "restricted_member" : "restricted";
    }
    if (t == "Left") return "left";
    if (t == "Banned") return "kicked";
    return "";
}

std::string TdLibTelegramSender::createChatInviteLink(int64_t chat_id,
                                                      std::string* error_out) {
    Json req = Json::objectOf({
        {"@type", Json("createChatInviteLink")},
        {"chat_id", Json(chat_id)},
        {"name", Json("Parlay assistant")},
        {"expiration_date", Json(0)},
        {"member_limit", Json(0)},
        {"creates_join_request", Json(false)},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return "";
    }
    const Json* link = resp.find("invite_link");
    return link ? link->asString() : "";
}

bool TdLibTelegramSender::unbanChatMember(int64_t chat_id, int64_t user_id) {
    Json req = Json::objectOf({
        {"@type", Json("setChatMemberStatus")},
        {"chat_id", Json(chat_id)},
        {"member_id", Json::objectOf({
            {"@type", Json("messageSenderUser")},
            {"user_id", Json(user_id)},
        })},
        {"status", Json::objectOf({{"@type", Json("chatMemberStatusLeft")}})},
    });
    Json resp = bot_.call(req, 30.0);
    return !resp.isNull() && !TdLibClient::isError(resp);
}

bool TdLibTelegramSender::approveChatJoinRequest(int64_t chat_id, int64_t user_id) {
    Json req = Json::objectOf({
        {"@type", Json("processChatJoinRequest")},
        {"chat_id", Json(chat_id)},
        {"user_id", Json(user_id)},
        {"approve", Json(true)},
    });
    Json resp = bot_.call(req, 30.0);
    return !resp.isNull() && !TdLibClient::isError(resp);
}

std::vector<int64_t> TdLibTelegramSender::getChatAdministrators(
    int64_t chat_id) {
    Json req = Json::objectOf({
        {"@type", Json("getChatAdministrators")},
        {"chat_id", Json(chat_id)},
    });
    Json resp = bot_.call(req, 30.0);
    std::vector<int64_t> out;
    if (resp.isNull() || TdLibClient::isError(resp)) return out;
    const Json* admins = resp.find("administrators");
    if (!admins) return out;
    for (const auto& a : admins->asArray()) {
        const Json* uid = a.find("user_id");
        if (uid) out.push_back(uid->asInt());
    }
    return out;
}

int64_t TdLibTelegramSender::getChatId(const std::string& username_or_id) {
    try {
        size_t used = 0;
        int64_t id = std::stoll(username_or_id, &used);
        if (used == username_or_id.size()) return id;
    } catch (...) {
    }
    std::string name = username_or_id;
    if (!name.empty() && name[0] == '@') name = name.substr(1);
    Json req = Json::objectOf({
        {"@type", Json("searchPublicChat")},
        {"username", Json(name)},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) return 0;
    const Json* id = resp.find("id");
    return id ? id->asInt() : 0;
}

bool TdLibTelegramSender::deleteMessage(int64_t chat_id,
                                        int64_t message_id) {
    Json req = Json::objectOf({
        {"@type", Json("deleteMessages")},
        {"chat_id", Json(chat_id)},
        {"message_ids", Json(Json::Array{Json(message_id)})},
        {"revoke", Json(true)},
    });
    Json resp = bot_.call(req, 30.0);
    return !resp.isNull() && !TdLibClient::isError(resp);
}

bool TdLibTelegramSender::leaveChat(int64_t chat_id) {
    Json req = Json::objectOf({
        {"@type", Json("leaveChat")},
        {"chat_id", Json(chat_id)},
    });
    Json resp = bot_.call(req, 30.0);
    return !resp.isNull() && !TdLibClient::isError(resp);
}

static int64_t tdForward(TdLibClient& bot, int64_t to_chat, int64_t from_chat,
                         int64_t message_id, bool send_copy) {
    Json req = Json::objectOf({
        {"@type", Json("forwardMessages")},
        {"chat_id", Json(to_chat)},
        {"topic_id", Json(nullptr)},
        {"from_chat_id", Json(from_chat)},
        {"message_ids", Json(Json::Array{Json(message_id)})},
        {"options", Json::objectOf({
            {"@type", Json("messageSendOptions")},
            {"disable_notification", Json(false)},
            {"from_background", Json(false)},
            {"protect_content", Json(false)},
            {"update_order_of_installed_sticker_sets", Json(false)},
        })},
        {"send_copy", Json(send_copy)},
        {"remove_caption", Json(false)},
    });
    Json resp = bot.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) return -1;
    // forwardMessages answers a messages object; the first
    // message's id is the delivered copy (broadcast cleanup).
    if (const Json* msgs = resp.find("messages")) {
        if (msgs->isArray() && msgs->size() > 0) {
            if (const Json* id = msgs->asArray()[0].find("id"))
                return id->asInt();
        }
    }
    return 0;  // delivered, id unknown
}

bool TdLibTelegramSender::forwardMessage(int64_t to_chat, int64_t from_chat,
                                         int64_t message_id) {
    return tdForward(bot_, to_chat, from_chat, message_id, false) >= 0;
}

bool TdLibTelegramSender::copyMessage(int64_t to_chat, int64_t from_chat,
                                      int64_t message_id) {
    return tdForward(bot_, to_chat, from_chat, message_id, true) >= 0;
}

int64_t TdLibTelegramSender::forwardMessageId(int64_t to_chat,
                                              int64_t from_chat,
                                              int64_t message_id) {
    return tdForward(bot_, to_chat, from_chat, message_id, false);
}

int64_t TdLibTelegramSender::copyMessageId(int64_t to_chat,
                                           int64_t from_chat,
                                           int64_t message_id) {
    return tdForward(bot_, to_chat, from_chat, message_id, true);
}

int64_t TdLibTelegramSender::sendDocument(int64_t chat_id,
                                          const std::string& filename,
                                          const std::string& content,
                                          const std::string& caption,
                                          std::string* error_out) {
    // TDLib sends documents from disk: stage the content under
    // data_dir, send, then unlink the temp file.
    std::error_code ec;
    std::filesystem::create_directories(data_dir_, ec);
    std::string tmp = data_dir_ + "/send-" +
                      std::to_string(chat_id) + "-" + filename;
    {
        std::ofstream out(tmp, std::ios::binary | std::ios::trunc);
        if (!out) {
            if (error_out) *error_out = "could not write " + tmp;
            return -1;
        }
        out << content;
    }
    std::string err;
    Json ft = formattedText(
        rich::hasRichOnlyMarkup(caption)
            ? rich::downgradeRichHtmlForClassic(caption)
            : caption,
        "HTML", err);
    if (ft.isNull()) ft = formattedText(rich::stripRichHtml(caption), "", err);
    Json doc = Json::objectOf({
        {"@type", Json("inputMessageDocument")},
        {"document", Json::objectOf({
            {"@type", Json("inputFileLocal")},
            {"path", Json(tmp)},
        })},
        {"caption", ft},
    });
    int64_t id = sendWithContent(chat_id, doc, Json(nullptr), 0, error_out);
    std::filesystem::remove(tmp, ec);
    return id;
}

int64_t TdLibTelegramSender::sendLocalFile(int64_t chat_id,
                                           const std::string& file_path,
                                           const std::string& caption,
                                           bool audio,
                                           std::string* error_out) {
    std::string err;
    if (rich::hasRichOnlyMarkup(caption) ||
        rich::stripRichHtml(caption).size() > 1024) {
        int64_t rich_id = sendRichMediaCaption(
            chat_id, audio ? "audio" : "document", file_path, caption,
            InlineKeyboard{}, &err);
        if (rich_id >= 0) return rich_id;
        std::cerr << "[rich] media rich equivalent failed in chat "
                  << chat_id << ": " << err
                  << "; sending classic caption\n";
        err.clear();
    }
    Json ft = formattedText(
        rich::hasRichOnlyMarkup(caption)
            ? rich::downgradeRichHtmlForClassic(caption)
            : caption,
        "HTML", err);
    if (ft.isNull()) ft = formattedText(caption, "", err);
    Json file = Json::objectOf({
        {"@type", Json("inputFileLocal")},
        {"path", Json(file_path)},
    });
    Json content;
    if (audio) {
        content = Json::objectOf({
            {"@type", Json("inputMessageAudio")},
            {"audio", file},
            {"duration", Json(static_cast<int64_t>(0))},
            {"title", Json("")},
            {"performer", Json("")},
            {"caption", ft},
        });
    } else {
        content = Json::objectOf({
            {"@type", Json("inputMessageDocument")},
            {"document", file},
            {"caption", ft},
        });
    }
    return sendWithContent(chat_id, content, Json(nullptr), 0, error_out);
}

int64_t TdLibTelegramSender::sendAudioFile(int64_t chat_id,
                                           const std::string& file_path,
                                           const std::string& caption,
                                           std::string* error_out) {
    return sendLocalFile(chat_id, file_path, caption, true, error_out);
}

int64_t TdLibTelegramSender::sendFile(int64_t chat_id,
                                      const std::string& file_path,
                                      const std::string& caption,
                                      std::string* error_out) {
    return sendLocalFile(chat_id, file_path, caption, false, error_out);
}

int64_t TdLibTelegramSender::sendAudio(int64_t chat_id,
                                       const std::string& audio,
                                       const std::string& caption,
                                       const InlineKeyboard& kb,
                                       std::string* error_out) {
    std::string err;
    Json ft = formattedText(caption, "HTML", err);
    if (ft.isNull()) ft = formattedText(caption, "", err);
    Json content = Json::objectOf({
        {"@type", Json("inputMessageAudio")},
        {"audio", Json::objectOf({
            {"@type", Json("inputFileRemote")},
            {"id", Json(audio)},
        })},
        {"duration", Json(static_cast<int64_t>(0))},
        {"title", Json("")},
        {"performer", Json("")},
        {"caption", ft},
    });
    return sendWithContent(chat_id, content, inlineMarkup(kb), 0, error_out);
}

std::string TdLibTelegramSender::getUserMention(int64_t user_id) {
    Json req = Json::objectOf({
        {"@type", Json("getUser")},
        {"user_id", Json(user_id)},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp))
        return std::to_string(user_id);
    const Json* first = resp.find("first_name");
    std::string name = first ? first->asString() : "";
    const Json* last = resp.find("last_name");
    if (last && !last->asString().empty()) {
        if (!name.empty()) name += " ";
        name += last->asString();
    }
    std::string uname = TdLibClient::usernameFromUserJson(resp);
    if (name.empty()) return std::to_string(user_id);
    if (!uname.empty()) return name + " (@" + uname + ")";
    return name;
}


bool TdLibTelegramSender::getUserProfileAudios(
    int64_t user_id, int limit, std::vector<ProfileAudio>& out,
    std::string& error_out) {
    // TDLib getUserProfileAudios (item 9): audios[] of audio
    // objects {duration,title,performer,file_name,audio:file}.
    Json req = Json::objectOf({
        {"@type", Json("getUserProfileAudios")},
        {"user_id", Json(user_id)},
        {"offset", Json(static_cast<int64_t>(0))},
        {"limit", Json(static_cast<int64_t>(limit))},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull()) {
        error_out = "getUserProfileAudios timed out";
        return false;
    }
    if (TdLibClient::isError(resp)) {
        error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    const Json* audios = resp.find("audios");
    if (!audios) return true;
    for (const auto& a : audios->asArray()) {
        ProfileAudio pa;
        if (const Json* v = a.find("title")) pa.title = v->asString();
        if (const Json* v = a.find("performer"))
            pa.performer = v->asString();
        if (const Json* v = a.find("file_name"))
            pa.file_name = v->asString();
        if (const Json* v = a.find("duration"))
            pa.duration_sec = v->asInt();
        if (const Json* file = a.find("audio")) {
            if (const Json* v = file->find("size"))
                pa.size_bytes = v->asInt();
            if (const Json* remote = file->find("remote"))
                if (const Json* v = remote->find("id"))
                    pa.file_id = v->asString();
        }
        out.push_back(pa);
    }
    return true;
}

bool TdLibTelegramSender::getMessageAudioFileId(int64_t chat_id,
                                                int64_t message_id,
                                                std::string& file_id_out,
                                                int64_t& size_out,
                                                int64_t& duration_out) {
    // TDLib getMessage (item 12): content messageAudio ->
    // audio.audio.remote.id.
    file_id_out.clear();
    size_out = 0;
    duration_out = 0;
    Json req = Json::objectOf({
        {"@type", Json("getMessage")},
        {"chat_id", Json(chat_id)},
        {"message_id", Json(message_id)},
    });
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) return false;
    const Json* content = resp.find("content");
    if (!content) return false;
    const Json* audio = content->find("audio");
    if (!audio) return false;
    if (const Json* v = audio->find("duration"))
        duration_out = v->asInt();
    const Json* file = audio->find("audio");
    if (!file) return false;
    if (const Json* v = file->find("size")) size_out = v->asInt();
    if (const Json* remote = file->find("remote"))
        if (const Json* v = remote->find("id"))
            file_id_out = v->asString();
    return !file_id_out.empty();
}

// --- Port group B (items 9-16) ---------------------------------------------
// Profile-audio bare /play (TgMusicBot), NetEase QR login
// (Music163bot-Go), file-id cache + cache chat (Music163bot-Go /
// music-bot _ensure_cached), library browse/maintain/retag
// (music-bot-navidrome), cross-service /resolve (music-bot
// resolver.py), upload/import intake (music-bot uploads.py).

namespace {
std::string jstr(const Json& j, const char* k) {
    const Json* v = j.find(k);
    return v ? v->asString() : "";
}
int64_t jint(const Json& j, const char* k) {
    const Json* v = j.find(k);
    return v ? v->asInt() : 0;
}
std::string esc(const std::string& s) { return ui_texts::htmlEscape(s); }
}  // namespace

std::vector<int64_t> Dispatcher::sudoIds() {
    std::vector<int64_t> out;
    std::set<int64_t> seen;
    if (cfg_.owner_id != 0 && seen.insert(cfg_.owner_id).second)
        out.push_back(cfg_.owner_id);
    for (const auto& m : store_.smembers("sudoers")) {
        try {
            int64_t id = std::stoll(m);
            if (id != 0 && seen.insert(id).second) out.push_back(id);
        } catch (...) {
        }
    }
    return out;
}

void Dispatcher::dmSudoers(const std::string& text,
                           const InlineKeyboard& kb) {
    for (int64_t id : sudoIds()) {
        std::string err;
        tg_.sendMessageHtml(id, text, kb, 0, &err);
    }
}

std::string Dispatcher::mintTrackToken(const std::string& track_id) {
    std::string token = ui_texts::trackToken(track_id);
    store_.set("deltok:" + token, track_id);
    return token;
}

void Dispatcher::captureFileId(int64_t chat_id, int64_t message_id,
                               const Json& track, int64_t user_id,
                               const std::string& file_path) {
    std::string track_id = jstr(track, "id");
    if (track_id.empty() || message_id <= 0) return;
    std::string file_id;
    int64_t size = 0, duration = 0;
    if (!tg_.getMessageAudioFileId(chat_id, message_id, file_id, size,
                                   duration) ||
        file_id.empty())
        return;
    Json body = Json::objectOf({
        {"id", Json(track_id)},
        {"file_id", Json(file_id)},
        {"title", Json(jstr(track, "title"))},
        {"artist", Json(jstr(track, "artist"))},
        {"album", Json(jstr(track, "album"))},
        {"source", Json(jstr(track, "source"))},
        {"from_user_id", Json(user_id)},
        {"from_chat_id", Json(chat_id)},
    });
    if (size > 0) body.set("size_bytes", Json(size));
    if (duration > 0) body.set("duration_sec", Json(duration));
    else if (jint(track, "duration_sec") > 0)
        body.set("duration_sec", Json(jint(track, "duration_sec")));
    size_t dot = file_path.rfind('.');
    if (dot != std::string::npos)
        body.set("file_ext", Json(file_path.substr(dot + 1)));
    ipc_.post("cache.song.put", body, 10);
}

std::string Dispatcher::ensureCachedFileId(const Json& track,
                                           int64_t user_id) {
    std::string known = jstr(track, "cached_file_id");
    if (known.empty()) known = jstr(track, "file_id");
    if (!known.empty()) return known;
    std::string track_id = jstr(track, "id");
    std::string file_path = jstr(track, "file_path");
    if (track_id.empty() || file_path.empty() ||
        !std::filesystem::exists(file_path))
        return "";
    auto now = std::chrono::steady_clock::now();
    auto fail = inline_cache_failures_.find(track_id);
    if (fail != inline_cache_failures_.end() && now < fail->second)
        return "";
    if (!inline_cache_inflight_.insert(track_id).second) return "";
    struct Guard {
        Dispatcher* d;
        std::string id;
        ~Guard() { d->inline_cache_inflight_.erase(id); }
    } guard{this, track_id};
    // Cache chat when set (Music163 /setcachechat), else the
    // requester's DM, deleted after capture (music-bot).
    int64_t target = 0;
    IpcResult cc = ipc_.post("cache.chat.get", Json::objectOf({}), 10);
    if (cc.ok) target = jint(cc.data, "cache_chat_id");
    bool dm_fallback = target == 0;
    if (dm_fallback) target = user_id;
    std::string err;
    int64_t msg = tg_.sendAudioFile(target, file_path, "", &err);
    std::string file_id;
    int64_t size = 0, duration = 0;
    if (msg > 0)
        tg_.getMessageAudioFileId(target, msg, file_id, size, duration);
    if (msg > 0 && dm_fallback) tg_.deleteMessage(target, msg);
    if (file_id.empty()) {
        inline_cache_failures_[track_id] = now + std::chrono::minutes(5);
        return "";
    }
    captureFileId(target, msg, track, user_id, file_path);
    return file_id;
}

Json Dispatcher::inlineCachedAudioResult(const Json& track,
                                         const std::string& id,
                                         const std::string& file_id,
                                         const InlineKeyboard& kb) {
    Json r = Json::objectOf({
        {"type", Json("audio_cached")},
        {"id", Json(id)},
        {"audio_file_id", Json(file_id)},
        {"title", Json(jstr(track, "title"))},
        {"performer", Json(jstr(track, "artist"))},
        {"caption", Json("<b>" + esc(jstr(track, "title")) + "</b> - " +
                         esc(jstr(track, "artist")))},
    });
    if (jint(track, "duration_sec") > 0)
        r.set("audio_duration", Json(jint(track, "duration_sec")));
    if (!kb.empty()) {
        Json::Array rows;
        for (const auto& row : kb) {
            Json::Array brow;
            for (const auto& b : row) {
                Json bj = Json::objectOf({{"text", Json(b.text)}});
                if (!b.url.empty()) bj.set("url", Json(b.url));
                else if (!b.callback_data.empty())
                    bj.set("callback_data", Json(b.callback_data));
                brow.push_back(bj);
            }
            rows.push_back(Json(brow));
        }
        r.set("reply_markup",
              Json::objectOf({{"inline_keyboard", Json(rows)}}));
    }
    return r;
}

// Item 9: bare /play plays the admin sender's profile audios
// (TgMusicBot play.go:138 + profile_audio.go). False = fall
// through to the usage reply.
bool Dispatcher::playProfileAudios(const CommandContext& ctx, bool force) {
    if (force || ctx.command != "play" || ctx.via_channel) return false;
    int64_t user = ctx.message.from.id;
    if (user <= 0 || ctx.message.from.is_bot) return false;
    int64_t chat = vcTarget(ctx);
    if (callActive(chat)) return false;
    if (!isChatAdmin(ctx.message.chat.id, user)) return false;
    auto now = std::chrono::steady_clock::now();
    std::vector<ProfileAudio> tracks;
    auto cached = profile_cache_.find(user);
    if (cached != profile_cache_.end() && now < cached->second.expires) {
        tracks = cached->second.tracks;
    } else if (now < profile_retry_at_) {
        return false;
    } else {
        std::vector<ProfileAudio> audios;
        std::string err;
        bool ok = tg_.getUserProfileAudios(user, 10, audios, err);
        int ttl_min = 5;
        if (ok) {
            std::set<std::string> seen;
            for (const auto& a : audios) {
                if (a.file_id.empty() || seen.count(a.file_id)) continue;
                if (a.size_bytes > 50LL * 1024 * 1024) continue;
                if (a.duration_sec > cfg_.duration_limit_min * 60)
                    continue;
                seen.insert(a.file_id);
                tracks.push_back(a);
                if (tracks.size() >= 10) break;
            }
            if (!tracks.empty()) ttl_min = 30;
        } else {
            // Flood-wait backoff (profile_audio.go getFloodWait).
            int wait = 0;
            for (const char* marker : {"retry after ", "FLOOD_WAIT_"}) {
                size_t pos = err.find(marker);
                if (pos != std::string::npos) {
                    try {
                        wait = std::stoi(err.substr(pos + strlen(marker)));
                    } catch (...) {
                    }
                }
            }
            if (wait > 0) {
                profile_retry_at_ = now + std::chrono::seconds(wait);
                if (wait > ttl_min * 60) ttl_min = wait / 60 + 1;
            }
        }
        profile_cache_[user] = {tracks,
                                now + std::chrono::minutes(ttl_min)};
    }
    if (tracks.empty()) return false;
    Json np2, track2;
    if (callActive(chat) || nowPlaying(chat, np2, track2)) return false;
    if (!playAllowed(ctx, false)) return true;  // denial already sent
    if (!ensureAssistant(ctx, chat)) return true;
    int queued = 0;
    bool first_done = false;
    for (const auto& a : tracks) {
        std::string title = a.title.empty() ? a.file_name : a.title;
        if (title.empty()) title = "Profile audio";
        if (!a.performer.empty()) title = a.performer + " — " + title;
        if (!first_done) {
            if (playRepliedFile(ctx, a.file_id, title, "audio")) {
                first_done = true;
                queued++;
            }
            continue;
        }
        // Rest queue silently: download + vc.play_file, no card
        // per track (handleMultipleTracks shape).
        std::string saved, derr;
        if (!tg_.downloadFile(a.file_id, cfg_.data_dir + "/replied",
                              saved, derr))
            continue;
        Json body = Json::objectOf({
            {"chat_id", Json(chat)},
            {"file_path", Json(saved)},
            {"file_id", Json(a.file_id)},
            {"title", Json(title)},
            {"kind", Json("audio")},
            {"requested_by", Json(user)},
        });
        IpcResult r = vcCall(ctx, "vc.play_file", body);
        if (r.ok) queued++;
    }
    if (queued > 1 && !ctx.silent_success)
        replyHtml(ctx, "Queued <b>" + std::to_string(queued) +
                           "</b> profile songs.");
    return true;
}

// Item 11: /nelogin [status] (Music163bot-Go handlers_login.go).
void Dispatcher::onNelogin(const CommandContext& ctx) {
    if (lowerStr(trim(ctx.args)) == "status") {
        IpcResult r = ipc_.post("netease.login.status",
                                Json::objectOf({}), 15);
        if (!r.ok) {
            reply(ctx, r.error_message);
            return;
        }
        std::string text = "<b>NetEase login</b>\nAuth: " +
                           esc(jstr(r.data, "auth"));
        if (!jstr(r.data, "nickname").empty())
            text += "\nAccount: " + esc(jstr(r.data, "nickname"));
        bool valid = r.data.find("valid") && r.data.find("valid")->asBool();
        bool cookie_ok = r.data.find("cookie_ok") &&
                         r.data.find("cookie_ok")->asBool();
        text += std::string("\nCookie: ") +
                (valid && cookie_ok ? "valid" : "needs /nelogin");
        if (!jstr(r.data, "error").empty())
            text += "\n" + esc(jstr(r.data, "error"));
        replyHtml(ctx, text);
        return;
    }
    if (nelogin_) {
        reply(ctx, "A NetEase QR login is already in progress.");
        return;
    }
    IpcResult r = ipc_.post("netease.login.qr", Json::objectOf({}), 30);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    std::string unikey = jstr(r.data, "unikey");
    std::string png_b64 = jstr(r.data, "qr_png_base64");
    int64_t expires = jint(r.data, "expires_in_sec");
    if (expires <= 0) expires = 180;
    std::string png;
    if (unikey.empty() || !scram::base64Decode(png_b64, png)) {
        reply(ctx, "NetEase QR login failed: bad backend response.");
        return;
    }
    std::error_code ec;
    std::filesystem::create_directories(cfg_.data_dir, ec);
    std::string path = cfg_.data_dir + "/netease-qr.png";
    {
        std::ofstream out(path, std::ios::binary | std::ios::trunc);
        out << png;
    }
    auto session = std::make_shared<NeloginSession>();
    session->unikey = unikey;
    session->chat_id = ctx.message.chat.id;
    session->user_id = ctx.message.from.id;
    InlineKeyboard kb = {{InlineButton::callback("Cancel login",
                                                 "pl:ne:cancel",
                                                 ButtonStyle::Danger)}};
    std::string caption =
        "<b>NetEase QR login</b>\nScan with the NetEase Cloud Music "
        "app and confirm. Expires in " +
        std::to_string(expires) + "s.";
    int64_t msg = replyPhoto(ctx, path, caption, kb, false);
    if (msg <= 0) {
        replyHtml(ctx, caption + "\n" + esc(jstr(r.data, "qr_url")));
        return;
    }
    session->message_id = msg;
    nelogin_ = session;
    // Poll worker: IPC only; caption edits enqueue to main.
    workers_.launch([this, session, expires] {
        auto edit = [this, session](const std::string& text, bool done) {
            std::lock_guard<std::mutex> lk(work_mu_);
            pending_work_.push_back([this, session, text, done] {
                std::string err;
                tg_.editMessageCaption(session->chat_id,
                                       session->message_id, text,
                                       InlineKeyboard{}, &err);
                if (done && nelogin_ == session) nelogin_.reset();
            });
        };
        int errors = 0;
        for (int64_t waited = 0; waited < expires + 10; waited++) {
            if (waitForShutdown(std::chrono::seconds(1)) || session->cancel.load()) return;
            IpcResult pr = ipc_.post(
                "netease.login.poll",
                Json::objectOf({{"unikey", Json(session->unikey)}}), 15);
            if (!pr.ok) {
                if (++errors >= 5) {
                    edit("<b>NetEase QR login failed</b>\n" +
                             esc(pr.error_message),
                         true);
                    return;
                }
                continue;
            }
            errors = 0;
            int64_t status = jint(pr.data, "status");
            std::string nick = jstr(pr.data, "nickname");
            if (!nick.empty()) session->nickname = nick;
            if (status == 802) {
                edit("<b>Scanned</b>" +
                         (session->nickname.empty()
                              ? std::string()
                              : " as " + esc(session->nickname)) +
                         "\nConfirm the login in the app.",
                     false);
            } else if (status == 800) {
                edit("<b>QR code expired.</b>\nRun /nelogin again.", true);
                return;
            } else if (status == 803) {
                std::string text = "<b>NetEase login successful</b>";
                if (!session->nickname.empty())
                    text += "\nAccount: " + esc(session->nickname);
                if (!jstr(pr.data, "note").empty())
                    text += "\n" + esc(jstr(pr.data, "note"));
                edit(text, true);
                return;
            } else if (waited % 15 == 14) {
                edit("<b>NetEase QR login</b>\nWaiting for scan… " +
                         std::to_string(expires - waited) + "s left.",
                     false);
            }
        }
        edit("<b>QR code expired.</b>\nRun /nelogin again.", true);
    });
}

void Dispatcher::cbNelogin(const TgCallbackQuery& cq,
                           const std::vector<std::string>& parts) {
    if (!isSudo(cq.from.id) || parts.size() < 3 || parts[2] != "cancel") {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    if (nelogin_) {
        nelogin_->cancel.store(true);
        nelogin_.reset();
    }
    answerCb(cq, "NetEase login cancelled.");
    if (cq.has_message) {
        std::string err;
        tg_.editMessageCaption(cq.chat_id, cq.message_id,
                               "<b>NetEase QR login cancelled.</b>",
                               InlineKeyboard{}, &err);
    }
}

// Item 12: /setcachechat [chat-id|@username|off] (Music163 app.go).
void Dispatcher::onSetCacheChat(const CommandContext& ctx) {
    std::string arg = trim(ctx.args);
    int64_t target = 0;
    bool have_target = false;
    if (arg.empty()) {
        if (isGroup(ctx)) {
            target = ctx.message.chat.id;
            have_target = true;
        } else {
            IpcResult r = ipc_.post("cache.chat.get",
                                    Json::objectOf({}), 10);
            int64_t cur = r.ok ? jint(r.data, "cache_chat_id") : 0;
            replyHtml(ctx,
                      "<b>Cache chat</b>\nCurrent: " +
                          (cur == 0 ? std::string("unset (inline "
                                                  "pre-uploads go to "
                                                  "the requester DM)")
                                    : "<code>" + std::to_string(cur) +
                                          "</code>") +
                          "\nRun <code>/setcachechat</code> in a group, "
                          "or <code>/setcachechat &lt;chat-id&gt;</code>, "
                          "<code>/setcachechat off</code> to clear.");
            return;
        }
    } else if (lowerStr(arg) == "off" || lowerStr(arg) == "clear" ||
               arg == "0") {
        target = 0;
        have_target = true;
    } else {
        target = tg_.getChatId(arg);
        have_target = target != 0;
        if (!have_target) {
            reply(ctx, "Could not resolve chat: " + arg);
            return;
        }
    }
    if (!have_target) return;
    IpcResult r = ipc_.post(
        "cache.chat.set",
        Json::objectOf({{"chat_id", Json(target)}}), 10);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    reply(ctx, target == 0
                   ? "Cache chat cleared. Inline pre-uploads go to "
                     "the requester DM."
                   : "Cache chat set to " + std::to_string(target) + ".");
}

// Item 14: /library [query] browse + tag preview buttons.
void Dispatcher::onLibrary(const CommandContext& ctx) {
    IpcResult r = ipc_.post(
        "library.browse",
        Json::objectOf({{"query", Json(trim(ctx.args))},
                        {"limit", Json(int64_t{20})}}),
        15);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    const Json* albums = r.data.find("albums");
    const Json* tracks = r.data.find("tracks");
    std::string text = "<b>Library</b>";
    if (albums && albums->size() > 0) {
        text += "\n\n<b>Albums</b>";
        size_t shown = 0;
        for (const auto& a : albums->asArray()) {
            if (shown++ >= 10) break;
            text += "\n• " + esc(jstr(a, "artist")) + " — " +
                    esc(jstr(a, "album")) + " (" +
                    std::to_string(jint(a, "tracks")) + ")";
        }
    }
    InlineKeyboard kb;
    if (tracks && tracks->size() > 0) {
        text += "\n\n<b>Tracks</b>";
        size_t shown = 0;
        for (const auto& t : tracks->asArray()) {
            if (shown++ >= 20) break;
            text += "\n• " + esc(jstr(t, "artist")) + " — " +
                    esc(jstr(t, "title"));
            if (!jstr(t, "album").empty())
                text += " · " + esc(jstr(t, "album"));
            if (kb.size() < 5 && !jstr(t, "id").empty())
                kb.push_back({InlineButton::callback(
                    "Tags: " + jstr(t, "title").substr(0, 24),
                    "pl:lib:tags:" + mintTrackToken(jstr(t, "id")),
                    ButtonStyle::Primary)});
        }
    } else {
        text += "\nNo library tracks matched.";
    }
    replyKb(ctx, text, kb);
}

namespace {
std::string previewText(const Json& d, const std::string& kind) {
    std::string text = "<b>" +
                       std::string(kind == "retag" ? "Retag" : "Maintain") +
                       " preview</b>\nFiles to change: " +
                       std::to_string(jint(d, "count")) +
                       "\nUnsupported containers: " +
                       std::to_string(jint(d, "unsupported"));
    const Json* files = d.find("files");
    if (files) {
        size_t shown = 0;
        for (const auto& f : files->asArray()) {
            if (shown++ >= 8) {
                text += "\n…";
                break;
            }
            text += "\n• " + esc(jstr(f, "title"));
            const Json* changes = f.find("changes");
            if (changes && changes->size() > 0) {
                text += " (";
                bool first = true;
                for (const auto& c : changes->asArray()) {
                    if (!first) text += ", ";
                    text += esc(c.asString());
                    first = false;
                }
                text += ")";
            }
        }
    }
    text += "\nPreview expires in 2 hours. Apply writes exactly "
            "these values; changed files refuse the apply.";
    return text;
}
}  // namespace

void Dispatcher::onMaintain(const CommandContext& ctx) {
    IpcResult r = ipc_.post(
        "library.maintain.preview",
        Json::objectOf(
            {{"query", Json(trim(ctx.args))},
             {"scope", Json(std::to_string(ctx.message.from.id))}}),
        30);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    std::string pid = jstr(r.data, "preview_id");
    InlineKeyboard kb = {
        {InlineButton::callback("Apply maintain",
                                "pl:lib:maintain:" + pid,
                                ButtonStyle::Success),
         InlineButton::callback("Stop", "pl:lib:stop:" + pid,
                                ButtonStyle::Danger)}};
    replyKb(ctx, previewText(r.data, "maintain"), kb);
}

void Dispatcher::onRetag(const CommandContext& ctx) {
    IpcResult r = ipc_.post(
        "library.retag.preview",
        Json::objectOf(
            {{"query", Json(trim(ctx.args))},
             {"scope", Json(std::to_string(ctx.message.from.id))}}),
        30);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    std::string pid = jstr(r.data, "preview_id");
    InlineKeyboard kb = {
        {InlineButton::callback("Apply retag", "pl:lib:retag:" + pid,
                                ButtonStyle::Success),
         InlineButton::callback("Stop", "pl:lib:stop:" + pid,
                                ButtonStyle::Danger)}};
    replyKb(ctx, previewText(r.data, "retag"), kb);
}

void Dispatcher::cbLib(const TgCallbackQuery& cq,
                       const std::vector<std::string>& parts) {
    if (parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    const std::string& arg = parts[3];
    if (verb == "tags") {
        std::string track_id = arg;
        if (auto mapped = store_.get("deltok:" + arg)) track_id = *mapped;
        IpcResult r = ipc_.post(
            "library.tags",
            Json::objectOf({{"id", Json(track_id)}}), 15);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        answerCb(cq, "");
        const Json* tags = r.data.find("tags");
        const Json* proposed = r.data.find("proposed");
        auto line = [&](const char* label, const char* key) {
            std::string cur = tags ? jstr(*tags, key) : "";
            std::string prop = proposed ? jstr(*proposed, key) : "";
            std::string out = "\n" + std::string(label) + ": " +
                              esc(cur.empty() ? "—" : cur);
            if (!prop.empty() && prop != cur)
                out += " → " + esc(prop);
            return out;
        };
        bool writable = r.data.find("writable") &&
                        r.data.find("writable")->asBool();
        std::string text = "<b>Tags</b>" + line("Title", "title") +
                           line("Artist", "artist") +
                           line("Album", "album") +
                           line("Genre", "genre") +
                           line("Track", "track") +
                           line("Year", "year") +
                           (writable ? "" : "\nTag writing unsupported "
                                            "for this container "
                                            "(mp3/flac only).");
        std::string err;
        tg_.sendMessageHtml(cq.chat_id, text, InlineKeyboard{}, 0, &err);
        return;
    }
    if (!isSudo(cq.from.id)) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    std::string scope = std::to_string(cq.from.id);
    if (verb == "stop") {
        IpcResult r = ipc_.post(
            "library.retag.stop",
            Json::objectOf({{"preview_id", Json(arg)},
                            {"scope", Json(scope)}}),
            15);
        answerCb(cq, r.ok ? "Preview dropped." : r.error_message, !r.ok);
        if (r.ok) editCbCard(cq, "Preview dropped.", InlineKeyboard{});
        return;
    }
    if (verb == "maintain" || verb == "retag") {
        IpcResult r = ipc_.post(
            verb == "maintain" ? "library.maintain.apply"
                               : "library.retag.apply",
            Json::objectOf({{"preview_id", Json(arg)},
                            {"scope", Json(scope)}}),
            60);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        std::string text = "<b>" +
                           std::string(verb == "retag" ? "Retag"
                                                       : "Maintain") +
                           " applied</b>\nApplied: " +
                           std::to_string(jint(r.data, "applied")) +
                           "\nSkipped unsupported: " +
                           std::to_string(jint(r.data,
                                               "skipped_unsupported"));
        const Json* failures = r.data.find("failures");
        if (failures && failures->size() > 0) {
            text += "\nFailures:";
            for (const auto& f : failures->asArray())
                text += "\n• " + esc(f.asString());
        }
        answerCb(cq, "Applied.");
        editCbCard(cq, text, InlineKeyboard{});
        return;
    }
    answerCb(cq, ui_texts::kToastUnknownAction, true);
}

// Item 15: /resolve <url> cross-service canonicalisation.
void Dispatcher::onResolve(const CommandContext& ctx) {
    std::string url = trim(ctx.args);
    if (url.empty()) {
        replyHtml(ctx,
                  "<b>Resolve</b>\n<code>/resolve &lt;url&gt;</code> — "
                  "Apple Music, Spotify, Tidal, Shazam, YouTube or "
                  "Deezer link to its canonical Deezer match.");
        return;
    }
    IpcResult r = ipc_.post("link.resolve",
                            Json::objectOf({{"url", Json(url)}}), 30);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    std::string text = "<b>Resolved</b>\n" + esc(jstr(r.data, "artist")) +
                       " — " + esc(jstr(r.data, "title")) +
                       "\nSource: " + esc(jstr(r.data, "source")) +
                       " · " + esc(jstr(r.data, "kind"));
    InlineKeyboard kb;
    if (!jstr(r.data, "deezer_url").empty()) {
        text += "\nDeezer: " + esc(jstr(r.data, "deezer_url"));
        kb.push_back({InlineButton::link("Open on Deezer",
                                         jstr(r.data, "deezer_url"))});
    }
    replyKb(ctx, text, kb);
}

// Item 16: /upload status + pending, /import manual match.
void Dispatcher::onUpload(const CommandContext& ctx) {
    IpcResult st = ipc_.post("upload.status", Json::objectOf({}), 15);
    IpcResult pend = ipc_.post("upload.pending", Json::objectOf({}), 15);
    if (!st.ok) {
        reply(ctx, st.error_message);
        return;
    }
    bool web = st.data.find("web_upload") &&
               st.data.find("web_upload")->asBool();
    std::string text =
        "<b>Upload intake</b>\nDrop folder: <code>" +
        esc(jstr(st.data, "upload_dir")) + "</code>\nLibrary: <code>" +
        esc(jstr(st.data, "library_dir")) + "</code>\nPending: " +
        std::to_string(jint(st.data, "pending")) +
        "\nWeb upload: " + (web ? "enabled" : "loopback only");
    InlineKeyboard kb;
    const Json* pending = pend.ok ? pend.data.find("pending") : nullptr;
    if (pending) {
        for (const auto& p : pending->asArray()) {
            const Json* audio = p.find("audio");
            text += "\n• <code>" + esc(jstr(p, "id")) + "</code> " +
                    esc(jstr(p, "name")) + " (" +
                    std::to_string(audio ? audio->size() : 0) +
                    " audio)";
            if (kb.size() < 5) {
                std::string id = jstr(p, "id");
                kb.push_back(
                    {InlineButton::callback("Keep " + id.substr(0, 12),
                                            "pl:up:keep:" + id,
                                            ButtonStyle::Primary),
                     InlineButton::callback("Identify",
                                            "pl:up:identify:" + id,
                                            ButtonStyle::Success),
                     InlineButton::callback("Reject",
                                            "pl:up:reject:" + id,
                                            ButtonStyle::Danger)});
            }
        }
    }
    replyKb(ctx, text, kb);
}

void Dispatcher::onImport(const CommandContext& ctx) {
    auto words = splitArgs(ctx.args);
    if (words.size() < 2) {
        replyHtml(ctx,
                  "<b>Import</b>\n<code>/import &lt;pending-id&gt; "
                  "&lt;streaming-url|deezer-album-id&gt;</code>");
        return;
    }
    IpcResult r = ipc_.post(
        "upload.import",
        Json::objectOf({{"id", Json(words[0])}, {"url", Json(words[1])}}),
        120);
    if (!r.ok) {
        reply(ctx, r.error_message);
        return;
    }
    replyHtml(ctx, "<b>Imported</b>\n" + esc(jstr(r.data, "artist")) +
                       " — " + esc(jstr(r.data, "album")) + "\n" +
                       std::to_string(jint(r.data, "imported")) +
                       " track(s) filed.");
}

void Dispatcher::cbUpload(const TgCallbackQuery& cq,
                          const std::vector<std::string>& parts) {
    if (!isSudo(cq.from.id) || parts.size() < 4) {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    const std::string& verb = parts[2];
    const std::string& id = parts[3];
    std::string action;
    if (verb == "keep") action = "upload.keep";
    else if (verb == "identify") action = "upload.identify";
    else if (verb == "reject") action = "upload.reject";
    else {
        answerCb(cq, ui_texts::kToastUnknownAction, true);
        return;
    }
    IpcResult r = ipc_.post(action,
                            Json::objectOf({{"id", Json(id)}}), 120);
    if (!r.ok) {
        answerCb(cq, r.error_message, true);
        return;
    }
    std::string text;
    if (verb == "reject") {
        text = "Upload rejected.";
    } else {
        text = "<b>Imported</b>\n" + esc(jstr(r.data, "artist")) +
               " — " + esc(jstr(r.data, "album")) + "\n" +
               std::to_string(jint(r.data, "imported")) +
               " track(s) filed.";
    }
    answerCb(cq, verb == "reject" ? "Rejected." : "Imported.");
    editCbCard(cq, text, InlineKeyboard{});
}

// --- Live voice (unification step 3) ----------------------------------------
// /live + /tem over the backend livevoice.* actions: Gemini Live
// in the voice chat, arbiter vs music, 30 voice templates,
// dual transport (live-token primary, API-key fallback). The
// status card is rich_ui::liveVoiceStatusCard (LIVE badge only
// when running); persona/transport picks are settingsCard tables
// with styled buttons, selected clearly marked. Callback edits
// use the classic equivalent (no rich-edit sender exists yet);
// the content and keyboard are identical.

namespace {

std::string liveStr(const Json& data, const char* key) {
    const Json* v = data.find(key);
    return v ? v->asString() : "";
}
bool liveBool(const Json& data, const char* key) {
    const Json* v = data.find(key);
    return v && v->asBool();
}
int64_t liveInt(const Json& data, const char* key) {
    const Json* v = data.find(key);
    return v ? v->asInt() : 0;
}
std::string liveCb(const std::string& verb, int64_t chat_id,
                   const std::string& arg = "") {
    std::string out = "pl:live:" + verb + ":" + std::to_string(chat_id);
    if (!arg.empty()) out += ":" + arg;
    return out;
}
const char* kLiveUsage =
    "<b>Live Voice</b>\n"
    "• <code>/live join</code> — start AI voice in the voice chat\n"
    "• <code>/live stop</code> — stop AI voice (music resumes)\n"
    "• <code>/live status</code> — state, transport, voice, participants\n"
    "• <code>/live persona [1-30 | voice name]</code> — pick a voice\n"
    "• <code>/live persona custom &lt;text&gt;</code> — custom persona\n"
    "• <code>/live transport [auto|token|apikey]</code> — transport pick\n"
    "• <code>/tem [1-30]</code> — voice templates";

}  // namespace

IpcResult Dispatcher::liveCall(const std::string& action, int64_t chat_id,
                               const Json& extra) {
    Json body = Json::objectOf({{"chat_id", Json(chat_id)}});
    if (extra.isObject())
        for (const auto& [k, v] : extra.asObject()) body.set(k, v);
    return ipc_.post(action, body, 30);
}

std::string Dispatcher::liveStatusHtml(const Json& data) {
    bool running = liveBool(data, "running");
    std::string out = running ? "<b>Live Voice — running</b>\n"
                              : "<b>Live Voice — idle</b>\n";
    auto line = [&](const std::string& label, const std::string& value) {
        if (!value.empty())
            out += "<b>" + label + ":</b> " + ui_texts::htmlEscape(value) +
                   "\n";
    };
    line("State", liveStr(data, "state"));
    if (!liveBool(data, "configured"))
        out += "<b>Configured:</b> no — set GEMINI_LIVE_TOKEN_URL or "
               "GEMINI_API_KEY on the backend\n";
    std::string transport = liveStr(data, "transport_configured");
    std::string active = liveStr(data, "transport_active");
    line("Transport", active.empty() ? transport
                                     : transport + " (active: " + active + ")");
    line("Model", liveStr(data, "model"));
    std::string voice = liveStr(data, "voice");
    std::string label = liveStr(data, "template_label");
    int64_t idx = liveInt(data, "template_index");
    line("Voice", voice + (label.empty() ? "" : " (" + label + ")") +
                      (idx > 0 ? " #" + std::to_string(idx) : "") +
                      (liveBool(data, "persona_custom") ? ", custom persona"
                                                        : ""));
    std::string who;
    if (const Json* parts = data.find("participants"))
        for (const auto& p : parts->asArray()) {
            if (!who.empty()) who += ", ";
            who += p.asString();
        }
    line("In call", who.empty() ? "—" : who);
    line("Speaker", liveStr(data, "speaker"));
    line("Music", liveStr(data, "music_state"));
    line("Last error", liveStr(data, "last_error"));
    if (!out.empty() && out.back() == '\n') out.pop_back();
    return out;
}

InlineKeyboard Dispatcher::liveStatusKeyboard(int64_t chat_id, bool running) {
    InlineKeyboard kb;
    if (running) {
        kb.push_back({InlineButton::callback("Stop Live",
                                             liveCb("stop", chat_id),
                                             ButtonStyle::Danger),
                      InlineButton::callback("Refresh",
                                             liveCb("status", chat_id),
                                             ButtonStyle::Primary)});
    } else {
        kb.push_back({InlineButton::callback("Join Live",
                                             liveCb("join", chat_id),
                                             ButtonStyle::Success),
                      InlineButton::callback("Refresh",
                                             liveCb("status", chat_id),
                                             ButtonStyle::Primary)});
    }
    kb.push_back({InlineButton::callback("Persona / Voice",
                                         liveCb("persona", chat_id),
                                         ButtonStyle::Primary),
                  InlineButton::callback("Transport",
                                         liveCb("transport", chat_id),
                                         ButtonStyle::Default)});
    return kb;
}

rich_ui::RichCard Dispatcher::liveStatusCard(int64_t chat_id,
                                             const Json& data) {
    std::vector<std::string> participants;
    if (const Json* parts = data.find("participants"))
        for (const auto& p : parts->asArray())
            participants.push_back(p.asString());
    std::string transport = liveStr(data, "transport_configured");
    std::string active = liveStr(data, "transport_active");
    std::vector<std::pair<std::string, std::string>> rows = {
        {"Transport",
         active.empty() ? transport : transport + " (active: " + active + ")"},
        {"Template",
         liveStr(data, "template_label") + " #" +
             std::to_string(liveInt(data, "template_index"))},
        {"Speaker", liveStr(data, "speaker")},
        {"Music", liveStr(data, "music_state")},
        {"Configured", liveBool(data, "configured") ? "yes" : "no"},
        {"Last error", liveStr(data, "last_error")},
    };
    rich_ui::RichCard card = rich_ui::liveVoiceStatusCard(
        liveBool(data, "running"), participants, liveStr(data, "model"),
        liveStr(data, "voice"), liveStatusHtml(data), rows);
    card.keyboard = liveStatusKeyboard(chat_id, liveBool(data, "running"));
    return card;
}

rich_ui::RichCard Dispatcher::livePersonaCard(int64_t chat_id,
                                              const Json& data) {
    std::string classic = "<b>Live Voice — Persona / Voice</b>\n";
    classic += "<b>Current:</b> " +
               ui_texts::htmlEscape(liveStr(data, "voice")) + " (" +
               ui_texts::htmlEscape(liveStr(data, "template_label")) +
               ") #" + std::to_string(liveInt(data, "template_index")) +
               (liveBool(data, "persona_custom") ? ", custom persona" : "") +
               "\n";
    if (liveStr(data, "applies") == "next_join")
        classic += "<i>Applies on the next /live join.</i>\n";
    InlineKeyboard kb;
    std::vector<InlineButton> row;
    if (const Json* templates = data.find("templates")) {
        for (const auto& t : templates->asArray()) {
            int64_t idx = liveInt(t, "index");
            std::string voice = liveStr(t, "voice");
            bool selected = liveBool(t, "selected");
            classic += std::to_string(idx) + ". " +
                       ui_texts::htmlEscape(voice) + " (" +
                       ui_texts::htmlEscape(liveStr(t, "label")) + ", " +
                       ui_texts::htmlEscape(liveStr(t, "gender")) + ")" +
                       (selected ? " ✓" : "") + "\n";
            row.push_back(InlineButton::callback(
                (selected ? "✓ " : "") + std::to_string(idx) + " " + voice,
                liveCb("pick", chat_id, std::to_string(idx)),
                selected ? ButtonStyle::Success : ButtonStyle::Default));
            if (row.size() == 3) {
                kb.push_back(row);
                row.clear();
            }
        }
    }
    if (!row.empty()) kb.push_back(row);
    kb.push_back({InlineButton::callback("Back to Live",
                                         liveCb("status", chat_id),
                                         ButtonStyle::Primary)});
    if (!classic.empty() && classic.back() == '\n') classic.pop_back();
    std::vector<std::pair<std::string, std::string>> rows = {
        {"Current", liveStr(data, "voice") + " (" +
                        liveStr(data, "template_label") + ") #" +
                        std::to_string(liveInt(data, "template_index"))},
        {"Custom persona", liveBool(data, "persona_custom") ? "yes" : "no"},
        {"Applies", liveStr(data, "applies") == "next_join"
                        ? "next /live join"
                        : "now"},
    };
    return rich_ui::settingsCard("Live Voice — Persona / Voice", rows,
                                 "30 Gemini prebuilt voices, one shared "
                                 "Hindi persona. Tap a voice to pick it.",
                                 kb, classic);
}

rich_ui::RichCard Dispatcher::liveTransportCard(int64_t chat_id,
                                                const Json& data) {
    std::string pref = liveStr(data, "transport_configured");
    std::string classic = "<b>Live Voice — Transport</b>\n";
    classic += "<b>Preference:</b> " + ui_texts::htmlEscape(pref) + "\n";
    classic += "<b>Active:</b> " +
               ui_texts::htmlEscape(liveStr(data, "transport_active")) +
               "\n";
    classic += "<b>Live-token leg:</b> " +
               std::string(liveBool(data, "token_configured")
                               ? "configured"
                               : "not configured (GEMINI_LIVE_TOKEN_URL)") +
               "\n";
    classic += "<b>API-key leg:</b> " +
               std::string(liveBool(data, "apikey_configured")
                               ? "configured"
                               : "not configured (GEMINI_API_KEY)") +
               "\n";
    classic += "<b>Model:</b> " + ui_texts::htmlEscape(liveStr(data, "model")) +
               "\n<i>Applies on the next /live join. A quota failure "
               "retries the other transport once.</i>";
    auto pick = [&](const std::string& label, const std::string& value) {
        bool selected = pref == value;
        return InlineButton::callback(
            (selected ? "✓ " : "") + label, liveCb("tset", chat_id, value),
            selected ? ButtonStyle::Success : ButtonStyle::Default);
    };
    InlineKeyboard kb = {
        {pick("Auto", "auto"), pick("Live token", "token"),
         pick("API key", "apikey")},
        {InlineButton::callback("Back to Live", liveCb("status", chat_id),
                                ButtonStyle::Primary)},
    };
    std::vector<std::pair<std::string, std::string>> rows = {
        {"Preference", pref},
        {"Active", liveStr(data, "transport_active")},
        {"Live-token leg",
         liveBool(data, "token_configured") ? "configured" : "not configured"},
        {"API-key leg",
         liveBool(data, "apikey_configured") ? "configured" : "not configured"},
        {"Model", liveStr(data, "model")},
    };
    return rich_ui::settingsCard(
        "Live Voice — Transport", rows,
        "Auto prefers the ephemeral live-token transport and falls "
        "back to the API key. A quota failure retries the other "
        "transport once.",
        kb, classic);
}

bool Dispatcher::replyLiveStatus(const CommandContext& ctx, int64_t chat_id,
                                 const IpcResult& r) {
    if (!r.ok) {
        replyError(ctx, r);
        return false;
    }
    replyRich(ctx, liveStatusCard(chat_id, r.data));
    return true;
}

bool Dispatcher::replyLivePersona(const CommandContext& ctx, int64_t chat_id) {
    IpcResult r = liveCall("livevoice.persona", chat_id);
    if (!r.ok) {
        replyError(ctx, r);
        return false;
    }
    replyRich(ctx, livePersonaCard(chat_id, r.data));
    return true;
}

bool Dispatcher::replyLiveTransport(const CommandContext& ctx,
                                    int64_t chat_id, const IpcResult& r) {
    if (!r.ok) {
        replyError(ctx, r);
        return false;
    }
    replyRich(ctx, liveTransportCard(chat_id, r.data));
    return true;
}

void Dispatcher::onLive(const CommandContext& ctx) {
    int64_t chat = vcTarget(ctx);
    std::vector<std::string> words = splitArgs(ctx.args);
    std::string verb = words.empty() ? "status" : lowerStr(words[0]);
    if (verb == "status") {
        replyLiveStatus(ctx, chat, liveCall("livevoice.status", chat));
        return;
    }
    if (verb == "join" || verb == "start" || verb == "on") {
        if (!canManageVc(ctx)) return;
        replyLiveStatus(ctx, chat, liveCall("livevoice.join", chat));
        return;
    }
    if (verb == "stop" || verb == "leave" || verb == "off") {
        if (!canManageVc(ctx)) return;
        replyLiveStatus(ctx, chat, liveCall("livevoice.leave", chat));
        return;
    }
    if (verb == "persona" || verb == "voice" || verb == "tem") {
        if (words.size() < 2) {
            replyLivePersona(ctx, chat);
            return;
        }
        if (!canManageVc(ctx)) return;
        std::string arg = lowerStr(words[1]);
        if (arg == "custom" || arg == "clear") {
            std::string text;
            if (arg == "custom") {
                // Everything after "/live persona custom".
                std::string raw = trim(ctx.args);
                size_t pos = raw.find(words[1]);
                text = pos == std::string::npos
                           ? ""
                           : trim(raw.substr(pos + words[1].size()));
                if (text.empty()) {
                    replyHtml(ctx, "Usage: <code>/live persona custom "
                                   "&lt;text&gt;</code>");
                    return;
                }
            }
            IpcResult r = liveCall(
                "livevoice.persona", chat,
                Json::objectOf({{"persona", Json(text)}}));
            if (!r.ok) {
                replyError(ctx, r);
                return;
            }
            replyRich(ctx, livePersonaCard(chat, r.data));
            return;
        }
        // Number or voice name: resolve a name against the
        // backend's template list (no second copy of the table).
        int64_t index = 0;
        try {
            size_t used = 0;
            index = std::stoll(words[1], &used);
            if (used != words[1].size()) index = 0;
        } catch (...) {
            index = 0;
        }
        if (index == 0) {
            IpcResult list = liveCall("livevoice.persona", chat);
            if (!list.ok) {
                replyError(ctx, list);
                return;
            }
            if (const Json* templates = list.data.find("templates"))
                for (const auto& t : templates->asArray())
                    if (lowerStr(liveStr(t, "voice")) == arg ||
                        lowerStr(liveStr(t, "label")) == arg) {
                        index = liveInt(t, "index");
                        break;
                    }
            if (index == 0) {
                replyHtml(ctx, "Unknown voice <code>" +
                                   ui_texts::htmlEscape(words[1]) +
                                   "</code>. Use /tem to see the 30 voices.");
                return;
            }
        }
        IpcResult r = liveCall(
            "livevoice.persona", chat,
            Json::objectOf({{"template_index", Json(index)}}));
        if (!r.ok) {
            replyError(ctx, r);
            return;
        }
        replyRich(ctx, livePersonaCard(chat, r.data));
        return;
    }
    if (verb == "transport") {
        if (words.size() < 2) {
            replyLiveTransport(ctx, chat,
                               liveCall("livevoice.transport", chat));
            return;
        }
        if (!canManageVc(ctx)) return;
        std::string value = lowerStr(words[1]);
        if (value == "api-key" || value == "api_key" || value == "key")
            value = "apikey";
        if (value != "auto" && value != "token" && value != "apikey") {
            replyHtml(ctx, "Usage: <code>/live transport "
                           "[auto|token|apikey]</code>");
            return;
        }
        replyLiveTransport(
            ctx, chat,
            liveCall("livevoice.transport", chat,
                     Json::objectOf({{"transport", Json(value)}})));
        return;
    }
    replyHtml(ctx, kLiveUsage);
}

void Dispatcher::onTem(const CommandContext& ctx) {
    // /tem is the Parlay template command: list, or pick by
    // number/name. Same surface as /live persona.
    CommandContext sub = ctx;
    sub.args = "persona" + (trim(ctx.args).empty() ? "" : " " + trim(ctx.args));
    onLive(sub);
}

void Dispatcher::cbLive(const TgCallbackQuery& cq,
                        const std::vector<std::string>& parts) {
    if (parts.size() < 4) {
        answerCb(cq, "🖐️", false);
        return;
    }
    const std::string& verb = parts[2];
    int64_t chat = 0;
    try {
        chat = std::stoll(parts[3]);
    } catch (...) {
        answerCb(cq, "🖐️", false);
        return;
    }
    bool mutation = verb == "join" || verb == "stop" || verb == "pick" ||
                    verb == "tset";
    if (mutation && !callbackCanControl(chat, cq.from.id)) {
        answerCb(cq, "You aren't allowed to control live voice here.", true);
        return;
    }
    auto render = [&](const rich_ui::RichCard& card, const std::string& toast) {
        if (!editCbCard(cq, card.classic_html, card.keyboard)) {
            std::string err;
            tg_.sendMessageHtml(chat, card.classic_html, card.keyboard, 0,
                                &err);
        }
        if (!toast.empty()) answerCb(cq, toast);
    };
    if (verb == "join" || verb == "stop" || verb == "status") {
        std::string action = verb == "join"    ? "livevoice.join"
                             : verb == "stop"  ? "livevoice.leave"
                                               : "livevoice.status";
        IpcResult r = liveCall(action, chat);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        render(liveStatusCard(chat, r.data),
               verb == "join"    ? "Live voice joining"
               : verb == "stop"  ? "Live voice stopped"
                                 : "");
        return;
    }
    if (verb == "persona" || verb == "pick") {
        Json extra;
        if (verb == "pick") {
            if (parts.size() < 5) {
                answerCb(cq, "🖐️", false);
                return;
            }
            int64_t index = 0;
            try {
                index = std::stoll(parts[4]);
            } catch (...) {
                answerCb(cq, "🖐️", false);
                return;
            }
            extra = Json::objectOf({{"template_index", Json(index)}});
        }
        IpcResult r = liveCall("livevoice.persona", chat, extra);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        render(livePersonaCard(chat, r.data),
               verb == "pick"
                   ? (liveStr(r.data, "applies") == "next_join"
                          ? "Voice picked — applies on next /live join"
                          : "Voice picked")
                   : "");
        return;
    }
    if (verb == "transport" || verb == "tset") {
        Json extra;
        if (verb == "tset") {
            if (parts.size() < 5) {
                answerCb(cq, "🖐️", false);
                return;
            }
            extra = Json::objectOf({{"transport", Json(parts[4])}});
        }
        IpcResult r = liveCall("livevoice.transport", chat, extra);
        if (!r.ok) {
            answerCb(cq, r.error_message, true);
            return;
        }
        render(liveTransportCard(chat, r.data),
               verb == "tset" ? "Transport picked — applies on next join"
                              : "");
        return;
    }
    answerCb(cq, "🖐️", false);
}

void Dispatcher::onAssistantUpdate(const Json& upd) {
    const Json* type = upd.find("@type");
    if (!type || type->asString() != "updateGroupCallParticipant") return;
    const Json* gcid = upd.find("group_call_id");
    const Json* participant = upd.find("participant");
    if (!gcid || !participant) return;
    auto chat_it = group_call_chats_.find(
        static_cast<int32_t>(gcid->asInt()));
    if (chat_it == group_call_chats_.end()) return;
    int64_t chat = chat_it->second;
    if (liveBool(*participant, "is_current_user")) return;
    int64_t user_id = 0;
    if (const Json* sender = participant->find("participant_id")) {
        if (const Json* uid = sender->find("user_id"))
            user_id = uid->asInt();
        else if (const Json* cid = sender->find("chat_id"))
            user_id = cid->asInt();
    }
    if (user_id == 0) return;
    // TDLib: empty order = the participant left the call.
    std::string action =
        liveStr(*participant, "order").empty() ? "left" : "joined";
    std::string name;
    auto name_it = live_user_names_.find(user_id);
    if (name_it != live_user_names_.end()) {
        name = name_it->second;
    } else if (user_id > 0) {
        name = tg_.getUserMention(user_id);
        // Strip a trailing " (@username)": the model context and
        // roster want the plain display name.
        size_t paren = name.rfind(" (@");
        if (paren != std::string::npos && !name.empty() &&
            name.back() == ')')
            name = name.substr(0, paren);
        live_user_names_[user_id] = name;
    }
    Json body = Json::objectOf({
        {"user_id", Json(user_id)},
        {"name", Json(name)},
        {"audio_source_id", Json(liveInt(*participant, "audio_source_id"))},
        {"action", Json(action)},
        {"is_speaking", Json(liveBool(*participant, "is_speaking"))},
    });
    IpcResult r = liveCall("livevoice.participant", chat, body);
    if (!r.ok)
        std::cerr << "[live] participant feed chat " << chat
                  << " failed: " << r.error_message << "\n";
}

// --- Step 4: listen rooms companion surface (Parlay bot.py) --------------
// /room [duration] creates a personal room (reply invites that user);
// in a group it opens/ensures the group room bound to the voice
// chat. /rooms lists the caller's rooms. Buttons are opaque
// owner-bound p:<token> callbacks (activate_room / control /
// reentry, plus join_room / leave_room for the rich room card);
// inline query "room" offers a confirm-to-create article. The
// backend (listenroom.*) is the authority; the core only verifies
// Telegram facts live and renders rich cards.

namespace {

bool parseRoomDuration(const std::string& text, int64_t& seconds_out) {
    // Parlay parse_duration: one value in s/m/h, 5m..24h.
    if (text.empty()) {
        seconds_out = 7200;
        return true;
    }
    char unit = text.back();
    int64_t mult = 0;
    if (unit == 's' || unit == 'S') mult = 1;
    else if (unit == 'm' || unit == 'M') mult = 60;
    else if (unit == 'h' || unit == 'H') mult = 3600;
    else return false;
    std::string digits = text.substr(0, text.size() - 1);
    if (digits.empty()) return false;
    for (char c : digits)
        if (c < '0' || c > '9') return false;
    int64_t amount = 0;
    try {
        amount = std::stoll(digits);
    } catch (...) {
        return false;
    }
    seconds_out = amount * mult;
    return seconds_out >= 300 && seconds_out <= 86400;
}

std::string roomDurationText(int64_t seconds) {
    if (seconds % 3600 == 0) return std::to_string(seconds / 3600) + " hour(s)";
    if (seconds % 60 == 0) return std::to_string(seconds / 60) + " minute(s)";
    return std::to_string(seconds) + " second(s)";
}

const Json* jsonField(const Json& obj, const std::string& key) {
    return obj.find(key);
}
std::string jsonStr(const Json& obj, const std::string& key) {
    const Json* v = obj.find(key);
    return v ? v->asString() : "";
}
int64_t jsonInt(const Json& obj, const std::string& key) {
    const Json* v = obj.find(key);
    return v ? v->asInt() : 0;
}

}  // namespace

std::string Dispatcher::listenRoomCallback(int64_t owner_id,
                                           const std::string& kind,
                                           const Json& payload) {
    Json body = Json::objectOf({{"owner_id", Json(owner_id)},
                                {"kind", Json(kind)},
                                {"payload", payload}});
    IpcResult r = ipc_.post("listenroom.callback_create", body, 10);
    if (!r.ok) return "";
    return jsonStr(r.data, "callback_data");
}

std::string Dispatcher::roomUrlFor(const Json& data,
                                   const std::string& room_id) {
    std::string url = jsonStr(data, "room_url");
    if (!url.empty()) return url;
    if (!bot_username_.empty())
        return "https://t.me/" + bot_username_ + "?startapp=" + room_id;
    if (!cfg_.mini_app_url.empty()) {
        std::string base = cfg_.mini_app_url;
        while (!base.empty() && base.back() == '/') base.pop_back();
        return base + "?room=" + room_id;
    }
    return "";
}

void Dispatcher::verifiedGroupFacts(int64_t chat_id, int64_t user_id,
                                    bool& member, bool& authority) {
    std::string status = tg_.getChatMemberStatus(chat_id, user_id);
    member = status == "creator" || status == "administrator" ||
             status == "member" || status == "restricted";
    authority = status == "creator" || isOwner(user_id) || isSudo(user_id) ||
                (member && isChatAdmin(chat_id, user_id));
    // Cache for Mini App gateway checks (fail-closed when stale).
    Json body = Json::objectOf({{"user_id", Json(user_id)},
                                {"chat_id", Json(chat_id)},
                                {"member", Json(member)},
                                {"authority", Json(authority)},
                                {"ttl_sec", Json(int64_t{600})}});
    ipc_.post("listenroom.membership", body, 10);
}

void Dispatcher::sendRoomCard(const CommandContext& ctx, const Json& data) {
    const Json* room = jsonField(data, "room");
    if (!room) {
        replyHtml(ctx, "Room is ready.");
        return;
    }
    std::string room_id = jsonStr(*room, "id");
    std::string kind = jsonStr(*room, "kind");
    std::vector<std::string> members;
    bool self_member = false;
    if (const Json* list = jsonField(*room, "members")) {
        for (const auto& m : list->asArray()) {
            int64_t mid = m.find("user_id") ? m.find("user_id")->asInt() : 0;
            if (mid == ctx.message.from.id) self_member = true;
            std::string name = jsonStr(m, "first_name");
            if (name.empty() && mid != 0)
                name = tg_.getUserMention(mid);  // full name, never UID
            std::string role = jsonStr(m, "role");
            if (!name.empty())
                members.push_back(name + (role.empty() ? "" : " (" + role + ")"));
        }
    }
    std::string now_playing;
    if (const Json* pb = jsonField(*room, "playback")) {
        if (const Json* track = jsonField(*pb, "track")) {
            if (track->find("title")) now_playing = jsonStr(*track, "title");
        }
    }
    std::string name = kind == "group" ? "Group Room" : "Personal Room";
    std::string classic = "<b>" + ui_texts::htmlEscape(name) + "</b>";
    if (!now_playing.empty())
        classic += "\nNow playing: " + ui_texts::htmlEscape(now_playing);
    classic += "\nListening now: " + std::to_string(members.size());
    // Join/leave block buttons act as the presser (owner 0 = any
    // verified human; the backend still gates admission).
    Json join_payload = Json::objectOf({{"room_id", Json(room_id)}});
    std::string join_cb = self_member
        ? "" : listenRoomCallback(0, "join_room", join_payload);
    std::string leave_cb = self_member
        ? listenRoomCallback(0, "leave_room", join_payload) : "";
    rich_ui::RichCard card = rich_ui::roomCard(
        name, members, now_playing, join_cb, leave_cb, classic);
    InlineKeyboard kb;
    std::string url = roomUrlFor(data, room_id);
    if (!url.empty())
        kb.push_back({InlineButton::link("Open room", url, ButtonStyle::Success)});
    // Owner-bound playback controls (Parlay _control_buttons).
    const Json* perms = jsonField(*room, "permissions");
    bool can_control = perms && perms->find("control") &&
                       perms->find("control")->asBool();
    std::string pb_status;
    if (const Json* pb = jsonField(*room, "playback"))
        pb_status = jsonStr(*pb, "status");
    if (can_control && !now_playing.empty()) {
        std::vector<InlineButton> row;
        const std::pair<const char*, const char*> verbs[] = {
            pb_status == "paused"
                ? std::pair<const char*, const char*>{"▸ Resume", "resume"}
                : std::pair<const char*, const char*>{"❚❚ Pause", "pause"},
            {"▸▸❙ Skip", "skip"}};
        for (const auto& [label, verb] : verbs) {
            Json payload = Json::objectOf({{"room_id", Json(room_id)},
                                           {"verb", Json(verb)}});
            std::string cb =
                listenRoomCallback(ctx.message.from.id, "control", payload);
            if (!cb.empty())
                row.push_back(InlineButton::callback(
                    label, cb,
                    std::string(verb) == "skip" ? ButtonStyle::Primary
                                                : ButtonStyle::Default));
        }
        if (!row.empty()) kb.push_back(row);
    }
    card.keyboard = kb;
    replyRich(ctx, card);
}

void Dispatcher::onRoom(const CommandContext& ctx) {
    int64_t uid = ctx.message.from.id;
    if (isGroup(ctx)) {
        bool member = false, authority = false;
        verifiedGroupFacts(ctx.message.chat.id, uid, member, authority);
        if (!member) {
            replyHtml(ctx, "Telegram group membership is required for the group room.");
            return;
        }
        std::string err;
        int32_t call_id = groupCallId(ctx.message.chat.id, err);
        Json body = Json::objectOf(
            {{"chat_id", Json(ctx.message.chat.id)},
             {"call_id", Json(int64_t{call_id > 0 ? call_id : 0})},
             {"owner_id", Json(uid)},
             {"member", Json(member)},
             {"authority", Json(authority)}});
        IpcResult r = ipc_.post("listenroom.ensure_group", body, 15);
        if (!r.ok) {
            replyError(ctx, r);
            return;
        }
        sendRoomCard(ctx, r.data);
        return;
    }
    std::vector<std::string> parts = splitArgs(ctx.args);
    if (parts.size() > 1) {
        replyHtml(ctx, "Usage: /room [5m-24h]");
        return;
    }
    int64_t duration = 7200;
    if (!parseRoomDuration(parts.empty() ? "" : parts[0], duration)) {
        replyHtml(ctx, "Duration must be from 5 minutes to 24 hours (such as 30m).");
        return;
    }
    Json body = Json::objectOf({{"owner_id", Json(uid)},
                                {"duration", Json(duration)}});
    if (ctx.message.has_reply_to && ctx.message.reply_from_id > 0 &&
        ctx.message.reply_from_id != uid) {
        body.set("invited_id", Json(ctx.message.reply_from_id));
    }
    IpcResult r = ipc_.post("listenroom.create", body, 15);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* room = jsonField(r.data, "room");
    std::string room_id = room ? jsonStr(*room, "id") : "";
    std::string url = roomUrlFor(r.data, room_id);
    std::string text = "Room ready for " + roomDurationText(duration) + ".";
    if (!url.empty()) {
        InlineKeyboard kb = {
            {InlineButton::link("Open room", url, ButtonStyle::Success)}};
        replyKb(ctx, text, kb);
    } else {
        sendRoomCard(ctx, r.data);
    }
}

void Dispatcher::onRooms(const CommandContext& ctx) {
    Json body = Json::objectOf({{"user_id", Json(ctx.message.from.id)}});
    IpcResult r = ipc_.post("listenroom.list", body, 15);
    if (!r.ok) {
        replyError(ctx, r);
        return;
    }
    const Json* rooms = jsonField(r.data, "rooms");
    if (!rooms || rooms->size() == 0) {
        replyHtml(ctx, "No active rooms. Create one with /room.");
        return;
    }
    std::string text = "<b>Your rooms</b>";
    InlineKeyboard kb;
    for (const auto& room : rooms->asArray()) {
        std::string kind = jsonStr(room, "kind");
        const Json* members = jsonField(room, "members");
        size_t count = members ? members->size() : 0;
        text += "\n• " + kind + " room — " + std::to_string(count) +
                " listening";
        std::string url = roomUrlFor(r.data, jsonStr(room, "id"));
        if (!url.empty())
            kb.push_back({InlineButton::link(
                "Open " + kind + " room", url, ButtonStyle::Success)});
    }
    replyKb(ctx, text, kb);
}

void Dispatcher::cbListenRoom(const TgCallbackQuery& cq,
                              const std::string& token) {
    Json get_body = Json::objectOf({{"token", Json(token)},
                                    {"user_id", Json(cq.from.id)}});
    IpcResult got = ipc_.post("listenroom.callback_get", get_body, 10);
    if (!got.ok) {
        answerCb(cq,
                 got.error_code == "unauthorized"
                     ? "This action belongs to another user."
                     : "This action expired.",
                 true);
        return;
    }
    const Json* record = jsonField(got.data, "callback");
    if (!record) {
        answerCb(cq, "This action expired.", true);
        return;
    }
    std::string kind = jsonStr(*record, "kind");
    int64_t owner_id = jsonInt(*record, "owner_id");
    const Json* payload = jsonField(*record, "payload");
    Json payload_obj = payload ? *payload : Json::objectOf({});
    const Json* result = jsonField(*record, "result");

    auto save_result = [&](const Json& value) {
        Json body = Json::objectOf({{"token", Json(token)},
                                    {"result", value}});
        return ipc_.post("listenroom.callback_result", body, 10);
    };
    auto edit_ready = [&](const std::string& room_id) {
        std::string url = roomUrlFor(Json::objectOf({}), room_id);
        InlineKeyboard kb;
        if (!url.empty())
            kb.push_back(
                {InlineButton::link("Open room", url, ButtonStyle::Success)});
        if (cq.has_message && cq.chat_id != 0 && cq.message_id != 0) {
            std::string err;
            tg_.editMessageText(cq.chat_id, cq.message_id,
                                "Parlay room ready.", kb, &err);
        }
        answerCb(cq, url.empty() ? "Room ready." : "Room ready — tap Open room.");
    };

    try {
        if (kind == "activate_room") {
            std::string room_id;
            if (result && result->find("room_id")) {
                room_id = jsonStr(*result, "room_id");
            } else {
                int64_t duration = jsonInt(payload_obj, "duration");
                if (duration <= 0) duration = 7200;
                Json body = Json::objectOf({{"owner_id", Json(owner_id)},
                                            {"duration", Json(duration)}});
                IpcResult r = ipc_.post("listenroom.create", body, 15);
                if (!r.ok) {
                    answerCb(cq, r.error_message, true);
                    return;
                }
                const Json* room = jsonField(r.data, "room");
                room_id = room ? jsonStr(*room, "id") : "";
                IpcResult saved = save_result(
                    Json::objectOf({{"room_id", Json(room_id)}}));
                if (saved.ok) {
                    const Json* saved_result = jsonField(saved.data, "result");
                    if (saved_result && saved_result->find("room_id"))
                        room_id = jsonStr(*saved_result, "room_id");
                }
            }
            edit_ready(room_id);
            return;
        }
        if (kind == "control") {
            std::string room_id = jsonStr(payload_obj, "room_id");
            std::string verb = jsonStr(payload_obj, "verb");
            bool member = true, authority = false;
            if (cq.chat_id < 0)
                verifiedGroupFacts(cq.chat_id, cq.from.id, member, authority);
            Json state_body = Json::objectOf(
                {{"room_id", Json(room_id)},
                 {"user_id", Json(owner_id)},
                 {"member", Json(member)},
                 {"authority", Json(authority)}});
            IpcResult state = ipc_.post("listenroom.state", state_body, 15);
            if (!state.ok) {
                answerCb(cq, state.error_message, true);
                return;
            }
            const Json* room = jsonField(state.data, "room");
            int64_t revision = room ? jsonInt(*room, "revision") : 0;
            Json body = Json::objectOf(
                {{"room_id", Json(room_id)},
                 {"user_id", Json(owner_id)},
                 {"action_id", Json("bot-control:" + token)},
                 {"expected_revision", Json(revision)},
                 {"action", Json(verb)},
                 {"payload", Json::objectOf({})},
                 {"member", Json(member)},
                 {"authority", Json(authority)}});
            IpcResult r = ipc_.post("listenroom.action", body, 95);
            if (!r.ok) {
                answerCb(cq, r.error_message, true);
                return;
            }
            std::string label = verb;
            if (!label.empty()) label[0] = std::toupper(label[0]);
            answerCb(cq, label + " sent.");
            return;
        }
        if (kind == "reentry") {
            if (result && result->find("room_id")) {
                edit_ready(jsonStr(*result, "room_id"));
                return;
            }
            std::string room_id = jsonStr(payload_obj, "room_id");
            Json body = Json::objectOf(
                {{"room_id", Json(room_id)},
                 {"user_id", Json(owner_id)},
                 {"action_id", Json("bot-reentry:" + token)},
                 {"expected_revision",
                  Json(jsonInt(payload_obj, "expected_revision"))},
                 {"action", Json("approve_reentry")},
                 {"payload", Json::objectOf(
                                 {{"user_id",
                                   Json(jsonInt(payload_obj, "user_id"))}})}});
            IpcResult r = ipc_.post("listenroom.action", body, 15);
            if (!r.ok) {
                answerCb(cq, r.error_message, true);
                return;
            }
            save_result(Json::objectOf({{"room_id", Json(room_id)}}));
            if (cq.has_message && cq.chat_id != 0 && cq.message_id != 0) {
                std::string url = roomUrlFor(r.data, room_id);
                InlineKeyboard kb;
                if (!url.empty())
                    kb.push_back({InlineButton::link("Open room", url,
                                                     ButtonStyle::Success)});
                std::string err;
                tg_.editMessageText(cq.chat_id, cq.message_id,
                                    "Re-entry approved.", kb, &err);
            }
            answerCb(cq, "Re-entry approved.");
            return;
        }
        if (kind == "join_room" || kind == "leave_room") {
            std::string room_id = jsonStr(payload_obj, "room_id");
            bool member = true, authority = false;
            if (cq.chat_id < 0)
                verifiedGroupFacts(cq.chat_id, cq.from.id, member, authority);
            if (kind == "join_room") {
                Json user = Json::objectOf(
                    {{"id", Json(cq.from.id)},
                     {"first_name", Json(cq.from.first_name)}});
                Json body = Json::objectOf({{"room_id", Json(room_id)},
                                            {"user", user},
                                            {"member", Json(member)},
                                            {"authority", Json(authority)}});
                IpcResult r = ipc_.post("listenroom.join", body, 15);
                answerCb(cq, r.ok ? "Joined the room — tap Open room."
                                  : r.error_message,
                         !r.ok);
                return;
            }
            Json state_body = Json::objectOf(
                {{"room_id", Json(room_id)},
                 {"user_id", Json(cq.from.id)},
                 {"member", Json(member)},
                 {"authority", Json(authority)}});
            IpcResult state = ipc_.post("listenroom.state", state_body, 15);
            if (!state.ok) {
                answerCb(cq, state.error_message, true);
                return;
            }
            const Json* room = jsonField(state.data, "room");
            Json body = Json::objectOf(
                {{"room_id", Json(room_id)},
                 {"user_id", Json(cq.from.id)},
                 {"action_id", Json("bot-leave:" + token + ":" +
                                    std::to_string(cq.from.id))},
                 {"expected_revision",
                  Json(room ? jsonInt(*room, "revision") : int64_t{0})},
                 {"action", Json("leave")},
                 {"payload", Json::objectOf({})},
                 {"member", Json(member)},
                 {"authority", Json(authority)}});
            IpcResult r = ipc_.post("listenroom.action", body, 15);
            answerCb(cq, r.ok ? "Left the room." : r.error_message, !r.ok);
            return;
        }
        if (kind == "compass_feedback") {
            answerCb(cq, "Compass is not configured yet.", true);
            return;
        }
        answerCb(cq, "Unsupported action.", true);
    } catch (const std::exception& e) {
        std::cerr << "[cb] listenroom handler threw: " << e.what() << "\n";
        answerCb(cq, "Room action failed.", true);
    }
}


// --- TODO1 group D ---------------------------------------------------
// Optional surfaces from FEATURE-GAP-AUDIT-2026-12-13 / NOT-ADDED:
// locales 13, Parvati moderation + welcome/notes/filters + AI
// chatbot, rustify companion controls, Music163 guest/programme,
// anti-spam, feel-me inbox, daslui thread voting, timed pause/mute
// revert, callback rate limiting. MiniApp chat API is apiChat below.

std::string Dispatcher::chatLang(int64_t chat_id) {
    std::string code = settingsFor(chat_id).language;
    return locales::supported(code) ? code : "en";
}
std::string Dispatcher::trChat(int64_t chat_id, const std::string& key) {
    return locales::tr(chatLang(chat_id), key);
}

int Dispatcher::parseDurationSec(const std::string& s0) {
    std::string s = lowerStr(trim(s0));
    if (s.empty()) return -1;
    int mult = 1;
    char last = s.back();
    if (last == 's') s.pop_back();
    else if (last == 'm') { mult = 60; s.pop_back(); }
    else if (last == 'h') { mult = 3600; s.pop_back(); }
    if (!isDigits(s)) return -1;
    long v = std::stol(s) * mult;
    if (v <= 0 || v > 86400) return -1;
    return static_cast<int>(v);
}

void Dispatcher::scheduleRevert(int64_t chat_id, const std::string& kind,
                                int seconds) {
    reverts_[chat_id] = {kind, std::chrono::steady_clock::now() +
                                   std::chrono::seconds(seconds)};
}

void Dispatcher::tickReverts() {
    auto now = std::chrono::steady_clock::now();
    std::vector<std::pair<int64_t, std::string>> due;
    for (auto it = reverts_.begin(); it != reverts_.end();) {
        if (it->second.second <= now) {
            due.emplace_back(it->first, it->second.first);
            it = reverts_.erase(it);
        } else ++it;
    }
    for (auto& [chat, kind] : due) {
        CommandContext ctx;
        ctx.message.chat.id = chat;
        ctx.message.message_id = 0;
        if (kind == "pause") {
            ctx.command = "resume";
            IpcResult r = ipc_.post(
                "resume", Json::objectOf({{"chat_id", Json(chat)}}), 15);
            if (r.ok) reply(ctx, trChat(chat, "resumed"));
        } else if (kind == "mute") {
            ctx.command = "unmute";
            std::string err;
            if (muteVoice(chat, false, err))
                reply(ctx, trChat(chat, "unmuted"));
        }
    }
}

// Anti-spam (tmb-rust >5/60s auto-ban, adapted): the source counted
// raw downloader requests; counting raw music commands would ban
// normal group use, so the counted event is a rate-limit DENIAL —
// >5 denials in 60s = hammering past the limiter. Owner/sudo exempt.
// Ban = persistent blacklist (existing /unblacklist lifts it).
void Dispatcher::noteRateDenial(const CommandContext& ctx) {
    int64_t user = ctx.message.from.id;
    if (user == 0 || isOwner(user) || isSudo(user)) return;
    if (store_.get("antispam:off")) return;
    // Chat admins are exempt (they moderate, they do not get
    // auto-blacklisted for bursting commands in their own group).
    auto admins = cachedAdmins(ctx.message.chat.id);
    if (std::find(admins.begin(), admins.end(), user) != admins.end())
        return;
    auto now = std::chrono::steady_clock::now();
    auto& v = spam_denials_[user];
    v.erase(std::remove_if(v.begin(), v.end(),
                           [&](auto t) { return now - t > std::chrono::seconds(60); }),
            v.end());
    v.push_back(now);
    if (v.size() > 5) {
        v.clear();
        store_.sadd("bl_users", std::to_string(user));
        reply(ctx, "Anti-spam: you kept sending commands past the rate "
                   "limit, so you are now blacklisted. An admin can lift "
                   "it with /unblacklist.");
        logToLogger("Anti-spam blacklisted user " + std::to_string(user));
    }
}

void Dispatcher::onAntispam(const CommandContext& ctx) {
    std::string a = lowerStr(trim(ctx.args));
    if (a == "off") {
        store_.set("antispam:off", "1");
        reply(ctx, "Anti-spam off.");
    } else if (a == "on") {
        store_.del("antispam:off");
        reply(ctx, "Anti-spam on: more than 5 rate-limit denials in "
                   "60s blacklists the sender (owner/sudo exempt).");
    } else {
        reply(ctx, std::string("Anti-spam is ") +
                       (store_.get("antispam:off") ? "off" : "on") +
                       ". Usage: /antispam on|off");
    }
}

// Callback rate limiting (Parvati 3s dedupe user+chat; rustify
// per-action budgets): identical tap (user+chat+data) inside 800ms
// is a double-tap and drops; >20 taps/10s per user+domain drops.
// Dropped taps still answer (toast), never spin.
bool Dispatcher::callbackRateLimited(const TgCallbackQuery& cq) {
    // Retry taps are intentional re-taps after state changes
    // (dl:retry Check Again), never double-tap spam.
    if (cq.data.find(":retry:") != std::string::npos) return false;
    auto now = std::chrono::steady_clock::now();
    std::string key = std::to_string(cq.from.id) + ":" +
                      std::to_string(cq.chat_id) + ":" + cq.data;
    auto it = cb_last_.find(key);
    if (it != cb_last_.end() &&
        now - it->second < std::chrono::milliseconds(800)) {
        answerCb(cq, "Slow down — that tap was already handled.");
        return true;
    }
    cb_last_[key] = now;
    if (cb_last_.size() > 4096) cb_last_.clear();
    std::string domain = cq.data;
    size_t a = domain.find(':');
    size_t b = a == std::string::npos ? a : domain.find(':', a + 1);
    if (b != std::string::npos) domain = domain.substr(0, b);
    std::string bkey = std::to_string(cq.from.id) + ":" + domain;
    auto& v = cb_budget_[bkey];
    v.erase(std::remove_if(v.begin(), v.end(),
                           [&](auto t) { return now - t > std::chrono::seconds(10); }),
            v.end());
    v.push_back(now);
    if (v.size() > 20) {
        answerCb(cq, "Too many taps — wait a few seconds.", true);
        return true;
    }
    return false;
}

// Target of a moderation command: replied-to sender, else first arg
// as id/@username. rest_args gets the remaining text (reason/title).
int64_t Dispatcher::moderationTarget(const CommandContext& ctx,
                                     std::string& rest_args) {
    rest_args = trim(ctx.args);
    if (ctx.message.has_reply_to && ctx.message.reply_from_id != 0)
        return ctx.message.reply_from_id;
    auto args = splitArgs(ctx.args);
    if (args.empty()) return 0;
    int64_t id = tg_.getChatId(args[0]);
    if (id == 0) return 0;
    size_t pos = ctx.args.find(args[0]);
    rest_args = pos == std::string::npos
                    ? ""
                    : trim(ctx.args.substr(pos + args[0].size()));
    return id;
}

void Dispatcher::onModeration(const CommandContext& ctx) {
    const std::string& cmd = ctx.command;
    int64_t chat = ctx.message.chat.id;
    if (isPrivate(ctx)) {
        reply(ctx, "Moderation commands work in a group.");
        return;
    }
    if (!adminCheck(ctx)) return;
    if (cmd == "pin" || cmd == "unpin") {
        if (!ctx.message.has_reply_to || ctx.message.reply_to_message_id == 0) {
            reply(ctx, "Reply to the message to " + cmd + ".");
            return;
        }
        std::string err;
        bool ok = tg_.pinMessage(chat, ctx.message.reply_to_message_id,
                                 cmd == "unpin", &err);
        reply(ctx, ok ? (cmd == "pin" ? "Pinned." : "Unpinned.")
                      : "Could not " + cmd + ": " + err +
                            " (I need pin rights).");
        return;
    }
    if (cmd == "purge") {
        // Delete from the replied-to message up to this command
        // (TDLib ids are not contiguous; deleteMessages ignores
        // unknown ids). Capped at 500 ids per purge.
        if (!ctx.message.has_reply_to || ctx.message.reply_to_message_id == 0) {
            reply(ctx, "Reply to the first message to purge from.");
            return;
        }
        int64_t from = ctx.message.reply_to_message_id;
        int64_t to = ctx.message.message_id;
        if (to < from) std::swap(from, to);
        if (to - from > 500) from = to - 500;
        std::vector<int64_t> ids;
        for (int64_t i = from; i <= to; ++i) ids.push_back(i);
        std::string err;
        bool ok = tg_.deleteMessages(chat, ids, &err);
        reply(ctx, ok ? "Purged messages in that range (unknown ids "
                        "are skipped by Telegram)."
                      : "Purge failed: " + err);
        return;
    }
    std::string rest;
    int64_t target = moderationTarget(ctx, rest);
    if (target == 0) {
        reply(ctx, "Usage: /" + cmd +
                       " (reply to a message, or /" + cmd +
                       " <user id|@username>)");
        return;
    }
    if (target == bot_id_ || isOwner(target)) {
        reply(ctx, "I will not moderate the owner or myself.");
        return;
    }
    std::string name = tg_.getUserMention(target);
    auto fill = [&](const std::string& key, const std::string& count) {
        std::string t = trChat(chat, key);
        size_t p = t.find("{user}");
        if (p != std::string::npos) t.replace(p, 6, name);
        p = t.find("{count}");
        if (p != std::string::npos) t.replace(p, 7, count);
        return t;
    };
    std::string err;
    if (cmd == "warn") {
        std::string key = "warn:" + std::to_string(chat) + ":" +
                          std::to_string(target);
        int count = 1;
        if (auto cur = store_.get(key)) {
            try { count = std::stoi(*cur) + 1; } catch (...) {}
        }
        store_.set(key, std::to_string(count));
        reply(ctx, fill("warned", std::to_string(count)) +
                       (rest.empty() ? "" : " Reason: " + rest));
        if (count >= 3) {
            store_.del(key);
            if (tg_.setMemberStatus(chat, target, "kick", 0, &err))
                reply(ctx, fill("kicked", "") + " (3 warnings)");
        }
        return;
    }
    if (cmd == "warnings") {
        auto cur = store_.get("warn:" + std::to_string(chat) + ":" +
                              std::to_string(target));
        reply(ctx, name + " has " + (cur ? *cur : std::string("0")) +
                       "/3 warnings here.");
        return;
    }
    if (cmd == "resetwarn") {
        store_.del("warn:" + std::to_string(chat) + ":" +
                   std::to_string(target));
        reply(ctx, "Warnings cleared for " + name + ".");
        return;
    }
    // ban [duration] | unban | kick | promote | demote
    int64_t until = 0;
    if (cmd == "ban" && !rest.empty()) {
        int secs = parseDurationSec(splitArgs(rest)[0]);
        if (secs > 0) until = static_cast<int64_t>(std::time(nullptr)) + secs;
    }
    if (tg_.setMemberStatus(chat, target, cmd, until, &err)) {
        if (cmd == "ban") reply(ctx, fill("banned", ""));
        else if (cmd == "kick") reply(ctx, fill("kicked", ""));
        else if (cmd == "unban") reply(ctx, "Unbanned " + name + ".");
        else if (cmd == "promote") reply(ctx, "Promoted " + name + " to admin.");
        else if (cmd == "demote") reply(ctx, "Demoted " + name + ".");
    } else {
        reply(ctx, "Could not " + cmd + " " + name + ": " + err +
                       " (I need the matching admin right).");
    }
}

void Dispatcher::onWelcome(const CommandContext& ctx) {
    int64_t chat = ctx.message.chat.id;
    std::string args = trim(ctx.args);
    std::string low = lowerStr(args);
    std::string key = "welcome:" + std::to_string(chat);
    if (args.empty()) {
        auto cur = store_.get(key);
        reply(ctx, std::string("Welcome is ") +
                       (cur && *cur != "off" ? "on" : "off") +
                       ". Usage: /welcome on|off|preview|set <text with {user}>");
        return;
    }
    if (low == "preview") {
        auto cur = store_.get(key);
        std::string text = (cur && *cur != "off" && *cur != "on")
                               ? *cur
                               : trChat(chat, "welcome");
        size_t p = text.find("{user}");
        if (p != std::string::npos)
            text.replace(p, 6, displayName(ctx.message.from));
        reply(ctx, text);
        return;
    }
    if (!adminCheck(ctx)) return;
    if (low == "on") { store_.set(key, "on"); reply(ctx, "Welcome on."); }
    else if (low == "off") { store_.set(key, "off"); reply(ctx, "Welcome off."); }
    else if (low.rfind("set ", 0) == 0) {
        store_.set(key, trim(args.substr(4)));
        reply(ctx, "Welcome text saved. {user} is replaced with the "
                   "new member's name.");
    } else reply(ctx, "Usage: /welcome on|off|preview|set <text>");
}

void Dispatcher::onNotes(const CommandContext& ctx) {
    int64_t chat = ctx.message.chat.id;
    std::string hash = "notes:" + std::to_string(chat);
    if (ctx.command == "notes") {
        auto all = store_.hgetall(hash);
        if (all.empty()) { reply(ctx, "No notes saved here."); return; }
        std::string out = "Notes:";
        for (auto& [k, v] : all) out += "\n#" + k;
        reply(ctx, out + "\nSend #name to show one, or /get name.");
        return;
    }
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        reply(ctx, "Usage: /save <name> <text> · /get <name> · "
                   "/notes · /clearnote <name>");
        return;
    }
    std::string name = lowerStr(args[0]);
    if (!name.empty() && name[0] == '#') name = name.substr(1);
    if (ctx.command == "get") {
        auto v = store_.hget(hash, name);
        reply(ctx, v ? *v : "No note named #" + name + ".");
        return;
    }
    if (!adminCheck(ctx)) return;
    if (ctx.command == "clearnote") {
        store_.hdel(hash, name);
        reply(ctx, "Note #" + name + " deleted.");
        return;
    }
    // /save name text...
    size_t pos = ctx.args.find(args[0]);
    std::string text = pos == std::string::npos
                           ? ""
                           : trim(ctx.args.substr(pos + args[0].size()));
    if (text.empty()) { reply(ctx, "Usage: /save <name> <text>"); return; }
    store_.hset(hash, name, text);
    reply(ctx, "Saved note #" + name + ".");
}

void Dispatcher::onFilters(const CommandContext& ctx) {
    int64_t chat = ctx.message.chat.id;
    std::string hash = "filters:" + std::to_string(chat);
    if (ctx.command == "filters") {
        auto all = store_.hgetall(hash);
        if (all.empty()) { reply(ctx, "No keyword filters here."); return; }
        std::string out = "Filters (keyword → auto-reply):";
        for (auto& [k, v] : all) out += "\n• " + k;
        reply(ctx, out);
        return;
    }
    if (!adminCheck(ctx)) return;
    if (ctx.command == "clearfilters") {
        for (auto& [k, v] : store_.hgetall(hash)) store_.hdel(hash, k);
        reply(ctx, "All filters cleared.");
        return;
    }
    auto args = splitArgs(ctx.args);
    if (args.empty()) {
        reply(ctx, "Usage: /filter <keyword> <reply text> · /filters · "
                   "/stopfilter <keyword> · /clearfilters");
        return;
    }
    std::string kw = lowerStr(args[0]);
    if (ctx.command == "stopfilter") {
        store_.hdel(hash, kw);
        reply(ctx, "Filter \"" + kw + "\" removed.");
        return;
    }
    size_t pos = ctx.args.find(args[0]);
    std::string text = pos == std::string::npos
                           ? ""
                           : trim(ctx.args.substr(pos + args[0].size()));
    if (text.empty()) { reply(ctx, "Usage: /filter <keyword> <reply text>"); return; }
    store_.hset(hash, kw, text);
    reply(ctx, "Filter set: when a message contains \"" + kw +
                   "\" I reply with that text. (Plain text reaches me "
                   "only if I am admin or privacy mode is off.)");
}

void Dispatcher::onChatbot(const CommandContext& ctx) {
    int64_t chat = ctx.message.chat.id;
    std::string a = lowerStr(trim(ctx.args));
    if (ctx.command == "resetbot" || ctx.command == "clearchat") {
        IpcResult r = ipc_.post("ai.reset",
                                Json::objectOf({{"chat_id", Json(chat)},
                                                {"user_id", Json(ctx.message.from.id)}}),
                                10);
        reply(ctx, r.ok ? "Chatbot memory cleared for this chat."
                        : "Could not clear: " + r.error_message);
        return;
    }
    std::string key = std::string(ctx.command == "gchatbot"
                                      ? "gchatbot:"
                                      : "chatbot:") +
                      std::to_string(chat);
    if (a.empty()) {
        reply(ctx, std::string("AI chatbot is ") +
                       (store_.get(key) ? "on" : "off") + " here. Usage: /" +
                       ctx.command + " on|off" +
                       (ctx.command == "gchatbot"
                            ? " (group: I answer when mentioned or replied to)"
                            : " (DM: I answer plain messages)"));
        return;
    }
    if (!isPrivate(ctx) && !adminCheck(ctx)) return;
    if (a == "on") { store_.set(key, "1"); reply(ctx, "AI chatbot on."); }
    else if (a == "off") { store_.del(key); reply(ctx, "AI chatbot off."); }
    else reply(ctx, "Usage: /" + ctx.command + " on|off");
}

bool Dispatcher::handleChatbotText(const TgMessage& msg) {
    bool dm = msg.chat.type == "private";
    std::string key = std::string(dm ? "chatbot:" : "gchatbot:") +
                      std::to_string(msg.chat.id);
    if (!store_.get(key)) return false;
    if (!dm) {
        // Group: only when addressed — @bot mention or reply to me.
        std::string low = lowerStr(msg.text);
        bool mentioned = !bot_username_.empty() &&
                         low.find("@" + lowerStr(bot_username_)) !=
                             std::string::npos;
        bool reply_to_me = msg.has_reply_to && bot_id_ != 0 &&
                           msg.reply_from_id == bot_id_;
        if (!mentioned && !reply_to_me) return false;
    }
    CommandContext ctx;
    ctx.message = msg;
    ctx.command = "chatbot";
    IpcResult r = ipc_.post("ai.chat",
                            Json::objectOf({{"chat_id", Json(msg.chat.id)},
                                            {"user_id", Json(msg.from.id)},
                                            {"text", Json(msg.text)}}),
                            60);
    if (!r.ok) {
        reply(ctx, "Chatbot unavailable: " + r.error_message);
        return true;
    }
    const Json* text = r.data.find("text");
    reply(ctx, text && !text->asString().empty()
                   ? text->asString()
                   : "I have nothing to say to that.");
    return true;
}

// Plain group text: #note trigger, keyword filters, addressed
// chatbot. Order: note > filter > chatbot.
bool Dispatcher::handlePlainGroupText(const TgMessage& msg) {
    std::string text = trim(msg.text);
    if (text.empty() || text[0] == '/') return false;
    CommandContext ctx;
    ctx.message = msg;
    ctx.command = "notes";
    if (text[0] == '#') {
        std::string name = lowerStr(splitArgs(text.substr(1)).empty()
                                        ? ""
                                        : splitArgs(text.substr(1))[0]);
        auto v = store_.hget("notes:" + std::to_string(msg.chat.id), name);
        if (v) { reply(ctx, *v); return true; }
    }
    std::string low = lowerStr(text);
    for (auto& [kw, reply_text] :
         store_.hgetall("filters:" + std::to_string(msg.chat.id))) {
        if (low.find(kw) != std::string::npos) {
            ctx.command = "filter";
            reply(ctx, reply_text);
            return true;
        }
    }
    return handleChatbotText(msg);
}

// feel-me person inbox: a stable nickname link; opening it arms the
// existing anonymous share-target flow. /inbox off rotates it away.
void Dispatcher::onInbox(const CommandContext& ctx) {
    int64_t user = ctx.message.from.id;
    std::string a = lowerStr(trim(ctx.args));
    if (a == "off" || a == "rotate") {
        if (auto old = store_.get("inboxnick:" + std::to_string(user)))
            store_.del("inboxtok:" + *old);
        store_.del("inboxnick:" + std::to_string(user));
        if (a == "off") {
            reply(ctx, "Your inbox link is off. /inbox makes a new one.");
            return;
        }
    }
    auto nick = store_.get("inboxnick:" + std::to_string(user));
    if (!nick) {
        nick = mintRunId();
        store_.set("inboxnick:" + std::to_string(user), *nick);
        store_.set("inboxtok:" + *nick, std::to_string(user));
    }
    reply(ctx, "Your anonymous music inbox:\nhttps://t.me/" +
                   bot_username_ + "?start=inbox_" + *nick +
                   "\nAnyone opening it can send you one song "
                   "anonymously; you can give feedback or report "
                   "(report blocks the sender). /inbox rotate makes a "
                   "new link, /inbox off disables it.");
}

// daslui thread voting: /votechat here (in the voting chat/thread)
// or /votechat off. DM Spotify links then post an Accept/Decline
// card into that chat/thread; first voter decides (existing cbVote).
void Dispatcher::onVoteChat(const CommandContext& ctx) {
    std::string a = lowerStr(trim(ctx.args));
    if (a == "off") {
        store_.del("votechat");
        reply(ctx, "Thread voting off.");
        return;
    }
    if (a == "here") {
        if (!adminCheck(ctx)) return;
        store_.set("votechat", std::to_string(ctx.message.chat.id) + ":" +
                                   std::to_string(ctx.message.thread_id));
        reply(ctx, "Voting chat set to this chat" +
                       (ctx.message.thread_id
                            ? " thread " +
                                  std::to_string(ctx.message.thread_id)
                            : std::string()) +
                       ". DM me a Spotify track link and it will be "
                       "posted here for an Accept/Decline vote.");
        return;
    }
    auto cur = store_.get("votechat");
    reply(ctx, cur ? "Voting chat: " + *cur +
                         " (chat:thread). /votechat here|off"
                   : "Thread voting is off. Run /votechat here inside "
                     "the voting chat or thread.");
}

// rustify companion controls -> backend spotify.* actions.
void Dispatcher::onCompanion(const CommandContext& ctx) {
    std::string action;
    Json body = Json::objectOf({{"user_id", Json(ctx.message.from.id)}});
    std::string args = trim(ctx.args);
    if (ctx.command == "skippage") action = "spotify.skippage";
    else if (ctx.command == "magic") action = "spotify.magic";
    else if (ctx.command == "profanity") action = "spotify.profanity";
    else {
        action = "spotify.whitelist";
        std::string verb = ctx.command == "addwhitelist" ? "add"
                           : ctx.command == "rmwhitelist" ? "remove"
                                                           : "list";
        args = verb + (args.empty() ? "" : " " + args);
    }
    if (!args.empty()) body.set("args", Json(args));
    IpcResult r = ipc_.post(action, body, 30);
    if (!r.ok) {
        reply(ctx, "Companion unavailable: " + r.error_message);
        return;
    }
    const Json* text = r.data.find("text");
    reply(ctx, text && !text->asString().empty() ? text->asString()
                                                 : "Done.");
}

// Music163 programme/podcast (dj radio programmes).
void Dispatcher::onProgramme(const CommandContext& ctx) {
    std::string q = trim(ctx.args);
    if (q.empty()) {
        reply(ctx, "Usage: /programme <search words> — NetEase DJ "
                   "radio programmes/podcasts.");
        return;
    }
    IpcResult r = ipc_.post("netease.programme",
                            Json::objectOf({{"query", Json(q)},
                                            {"limit", Json(10)}}),
                            30);
    if (!r.ok) {
        reply(ctx, "Programme search failed: " + r.error_message);
        return;
    }
    const Json* text = r.data.find("text");
    reply(ctx, text && !text->asString().empty()
                   ? text->asString()
                   : "No programmes found.");
}

// Music163 guest mode: Bot API guest queries have no TDLib update in
// this core (the bot session is TDLib, not Bot API polling), so the
// honest surface is inline mode, which covers the same use.
void Dispatcher::onGuest(const CommandContext& ctx) {
    reply(ctx, "Guest queries are a Bot API surface; this bot runs on "
               "TDLib, which does not deliver guest queries. The same "
               "use works through inline mode: type @" + bot_username_ +
               " <song> in any chat to search and send a track, or "
               "@" + bot_username_ + " np for now playing.");
}

// MiniApp chat/members/admin/DM (Parvati webapp.rs chat client).
bool Dispatcher::apiChat(const std::string& op, const Json& args,
                         Json& out, std::string& error) {
    auto getI = [&](const char* k) {
        const Json* v = args.find(k);
        return v ? v->asInt() : int64_t{0};
    };
    auto getS = [&](const char* k) {
        const Json* v = args.find(k);
        return v ? v->asString() : std::string();
    };
    int64_t chat = getI("chat_id");
    int64_t user = getI("user_id");
    auto denied = [&] {
        error = "chat access denied";
        return false;
    };
    if (user <= 0 || isBlUser(user)) return denied();
    if (op == "dm") {
        if (!isOwner(user)) return denied();
        int64_t to = getI("to_user_id");
        std::string text = getS("text");
        if (to <= 0 || text.empty()) { error = "to_user_id and text required"; return false; }
        std::string err;
        int64_t id = tg_.sendMessageHtml(to, ui_texts::htmlEscape(text),
                                         InlineKeyboard{}, 0, &err);
        if (id < 0) { error = err; return false; }
        out = Json::objectOf({{"message_id", Json(id)}});
        return true;
    }
    if (chat == 0 || !chatAllowed(chat) || isBlChat(chat)) return denied();
    const auto access = chat > 0
        ? MiniAppChatAccess{chat == user, false, chat == user, false, false}
        : tg_.miniAppAccess(chat, user, op == "send");
    if (!access.allows(op)) return denied();
    if (op == "history") {
        int limit = static_cast<int>(getI("limit"));
        if (limit <= 0 || limit > 100) limit = 50;
        return tg_.chatHistory(chat, limit, out, &error);
    }
    if (op == "members") {
        int limit = static_cast<int>(getI("limit"));
        if (limit <= 0 || limit > 200) limit = 100;
        return tg_.chatMembers(chat, limit, out, &error);
    }
    if (op == "send") {
        std::string text = getS("text");
        if (text.empty()) { error = "text required"; return false; }
        std::string err;
        int64_t id = tg_.sendMessageHtmlThread(
            chat, ui_texts::htmlEscape(text), InlineKeyboard{},
            getI("thread_id"), &err);
        if (id < 0) { error = err; return false; }
        out = Json::objectOf({{"message_id", Json(id)}});
        return true;
    }
    if (op == "delete") {
        std::string err;
        if (!tg_.deleteMessages(chat, {getI("message_id")}, &err)) {
            error = err;
            return false;
        }
        out = Json::objectOf({{"deleted", Json(true)}});
        return true;
    }
    if (op == "react") {
        std::string err;
        if (!tg_.reactMessage(chat, getI("message_id"), getS("emoji"), &err)) {
            error = err;
            return false;
        }
        out = Json::objectOf({{"reacted", Json(true)}});
        return true;
    }
    if (op == "read") {
        const auto id = getI("message_id");
        if (id <= 0 || !tg_.viewMessages(chat, {id})) {
            error = "unable to mark message as read";
            return false;
        }
        out = Json::objectOf({{"read", Json(true)}});
        return true;
    }
    if (op == "ban" || op == "unban") {
        std::string err;
        if (!tg_.setMemberStatus(chat, getI("target_user_id"), op, 0, &err)) {
            error = err;
            return false;
        }
        out = Json::objectOf({{op == "ban" ? "banned" : "unbanned",
                               Json(true)}});
        return true;
    }
    error = "unknown chat op";
    return false;
}



// --- TODO1-D TdLib sender: moderation / pin / purge / thread /
// MiniApp chat. All plain TDLib calls on the bot session.
namespace {
Json memberIdJson(int64_t user_id) {
    return Json::objectOf({{"@type", Json("messageSenderUser")},
                           {"user_id", Json(user_id)}});
}
}  // namespace

MiniAppChatAccess TdLibTelegramSender::miniAppAccess(
    int64_t chat_id, int64_t user_id, bool for_send) {
    const auto member = bot_.call(
        Json::objectOf({{"@type", Json("getChatMember")},
                        {"chat_id", Json(chat_id)},
                        {"member_id", memberIdJson(user_id)}}), 8.0);
    auto* status = member.find("status");
    if (!status || TdLibClient::isError(member)) return {};
    auto access = miniAppChatAccess(*status, Json{});
    if (!for_send || !access.member || access.send) return access;
    const auto chat = bot_.call(
        Json::objectOf({{"@type", Json("getChat")}, {"chat_id", Json(chat_id)}}), 8.0);
    return miniAppChatAccess(*status, chat);
}

bool TdLibTelegramSender::setMemberStatus(int64_t chat_id, int64_t user_id,
                                          const std::string& kind,
                                          int64_t until_date,
                                          std::string* error_out) {
    Json status;
    if (kind == "ban") {
        status = Json::objectOf(
            {{"@type", Json("chatMemberStatusBanned")},
             {"until_date", Json(until_date)}});
    } else if (kind == "unban" || kind == "kick" || kind == "demote") {
        // Left = not a member (unban/kick); demote to plain member.
        status = Json::objectOf(
            {{"@type", Json(kind == "demote" ? "chatMemberStatusMember"
                                             : "chatMemberStatusLeft")}});
    } else if (kind == "promote") {
        status = Json::objectOf({
            {"@type", Json("chatMemberStatusAdministrator")},
            {"can_be_edited", Json(true)},
            {"rights",
             Json::objectOf({
                 {"@type", Json("chatAdministratorRights")},
                 {"can_manage_chat", Json(true)},
                 {"can_change_info", Json(false)},
                 {"can_post_messages", Json(false)},
                 {"can_edit_messages", Json(false)},
                 {"can_delete_messages", Json(true)},
                 {"can_invite_users", Json(true)},
                 {"can_restrict_members", Json(true)},
                 {"can_pin_messages", Json(true)},
                 {"can_manage_topics", Json(false)},
                 {"can_promote_members", Json(false)},
                 {"can_manage_video_chats", Json(true)},
                 {"can_post_stories", Json(false)},
                 {"can_edit_stories", Json(false)},
                 {"can_delete_stories", Json(false)},
                 {"can_manage_direct_messages", Json(false)},
                 {"can_manage_tags", Json(false)},
                 {"is_anonymous", Json(false)},
             })},
        });
    } else {
        if (error_out) *error_out = "unknown member status " + kind;
        return false;
    }
    Json resp = bot_.call(
        Json::objectOf({{"@type", Json("setChatMemberStatus")},
                        {"chat_id", Json(chat_id)},
                        {"member_id", memberIdJson(user_id)},
                        {"status", status}}),
        30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::pinMessage(int64_t chat_id, int64_t message_id,
                                     bool unpin, std::string* error_out) {
    Json req = unpin
                   ? Json::objectOf({{"@type", Json("unpinChatMessage")},
                                     {"chat_id", Json(chat_id)},
                                     {"message_id", Json(message_id)}})
                   : Json::objectOf(
                         {{"@type", Json("pinChatMessage")},
                          {"chat_id", Json(chat_id)},
                          {"message_id", Json(message_id)},
                          {"disable_notification", Json(false)},
                          {"only_for_self", Json(false)}});
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::deleteMessages(
    int64_t chat_id, const std::vector<int64_t>& message_ids,
    std::string* error_out) {
    // TDLib caps deleteMessages batches; chunk at 100.
    for (size_t i = 0; i < message_ids.size(); i += 100) {
        Json::Array ids;
        for (size_t j = i; j < message_ids.size() && j < i + 100; ++j)
            ids.push_back(Json(message_ids[j]));
        Json resp = bot_.call(
            Json::objectOf({{"@type", Json("deleteMessages")},
                            {"chat_id", Json(chat_id)},
                            {"message_ids", Json(ids)},
                            {"revoke", Json(true)}}),
            30.0);
        if (resp.isNull() || TdLibClient::isError(resp)) {
            if (error_out) *error_out = TdLibClient::errorMessage(resp);
            return false;
        }
    }
    return true;
}

int64_t TdLibTelegramSender::sendMessageHtmlThread(
    int64_t chat_id, const std::string& text, const InlineKeyboard& kb,
    int64_t thread_id, std::string* error_out) {
    if (thread_id == 0)
        return sendMessageHtml(chat_id, text, kb, 0, error_out);
    // Classic formattedText into the forum topic: sendMessage with
    // message_thread_id. Rich messages have no thread field in the
    // sender seam today, so thread sends are classic HTML.
    Json parsed = bot_.call(
        Json::objectOf({{"@type", Json("parseTextEntities")},
                        {"text", Json(text)},
                        {"parse_mode",
                         Json::objectOf({{"@type",
                                          Json("textParseModeHTML")}})}}),
        30.0);
    Json formatted = parsed.isNull() || TdLibClient::isError(parsed)
                         ? Json::objectOf({{"@type", Json("formattedText")},
                                           {"text", Json(text)},
                                           {"entities", Json(Json::Array{})}})
                         : parsed;
    Json req = Json::objectOf({
        {"@type", Json("sendMessage")},
        {"chat_id", Json(chat_id)},
        {"message_thread_id", Json(thread_id)},
        {"input_message_content",
         Json::objectOf({{"@type", Json("inputMessageText")},
                         {"text", formatted},
                         {"disable_web_page_preview", Json(true)}})},
    });
    if (!kb.empty())
        req.set("reply_markup", rich::inlineKeyboardMarkupJson(kb));
    Json resp = bot_.call(req, 30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return -1;
    }
    const Json* id = resp.find("id");
    return id ? id->asInt() : 0;
}

bool TdLibTelegramSender::chatHistory(int64_t chat_id, int limit,
                                      Json& out, std::string* error_out) {
    Json resp = bot_.call(
        Json::objectOf({{"@type", Json("getChatHistory")},
                        {"chat_id", Json(chat_id)},
                        {"from_message_id", Json(0)},
                        {"offset", Json(0)},
                        {"limit", Json(limit)},
                        {"only_local", Json(false)}}),
        30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    Json::Array msgs;
    const Json* arr = resp.find("messages");
    if (arr) {
        for (auto& m : arr->asArray()) {
            if (m.isNull()) continue;
            std::string text;
            const Json* content = m.find("content");
            const Json* t = content ? content->find("text") : nullptr;
            const Json* tt = t ? t->find("text") : nullptr;
            if (tt) text = tt->asString();
            const Json* sender = m.find("sender_id");
            const Json* uid = sender ? sender->find("user_id") : nullptr;
            const Json* mid = m.find("id");
            const Json* date = m.find("date");
            msgs.push_back(Json::objectOf({
                {"message_id", Json(mid ? mid->asInt() : int64_t{0})},
                {"from_user_id", Json(uid ? uid->asInt() : int64_t{0})},
                {"date", Json(date ? date->asInt() : int64_t{0})},
                {"text", Json(text)},
            }));
        }
    }
    // TDLib returns newest first; MiniApp wants chronological.
    std::reverse(msgs.begin(), msgs.end());
    out = Json::objectOf({{"messages", Json(msgs)}});
    return true;
}

bool TdLibTelegramSender::chatMembers(int64_t chat_id, int limit,
                                      Json& out, std::string* error_out) {
    // Supergroup id = chat id without the -100 prefix.
    int64_t sg = chat_id;
    std::string s = std::to_string(chat_id);
    if (s.rfind("-100", 0) == 0) {
        try { sg = std::stoll(s.substr(4)); } catch (...) {}
    }
    Json resp = bot_.call(
        Json::objectOf(
            {{"@type", Json("getSupergroupMembers")},
             {"supergroup_id", Json(sg)},
             {"filter", Json::objectOf({{"@type",
                                         Json("supergroupMembersFilterRecent")}})},
             {"offset", Json(0)},
             {"limit", Json(limit)}}),
        30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    Json::Array members;
    const Json* arr = resp.find("members");
    if (arr) {
        for (auto& m : arr->asArray()) {
            const Json* mid = m.find("member_id");
            const Json* uid = mid ? mid->find("user_id") : nullptr;
            const Json* status = m.find("status");
            const Json* st = status ? status->find("@type") : nullptr;
            members.push_back(Json::objectOf({
                {"user_id", Json(uid ? uid->asInt() : int64_t{0})},
                {"status", Json(st ? st->asString() : std::string())},
            }));
        }
    }
    const Json* total = resp.find("total_count");
    out = Json::objectOf(
        {{"members", Json(members)},
         {"total_count", Json(total ? total->asInt() : int64_t{0})}});
    return true;
}

bool TdLibTelegramSender::reactMessage(int64_t chat_id, int64_t message_id,
                                       const std::string& emoji,
                                       std::string* error_out) {
    Json resp = bot_.call(
        Json::objectOf(
            {{"@type", Json("addMessageReaction")},
             {"chat_id", Json(chat_id)},
             {"message_id", Json(message_id)},
             {"reaction_type",
              Json::objectOf({{"@type", Json("reactionTypeEmoji")},
                              {"emoji", Json(emoji)}})},
             {"is_big", Json(false)},
             {"update_recent_reactions", Json(true)}}),
        30.0);
    if (resp.isNull() || TdLibClient::isError(resp)) {
        if (error_out) *error_out = TdLibClient::errorMessage(resp);
        return false;
    }
    return true;
}

bool TdLibTelegramSender::viewMessages(
    int64_t chat_id, const std::vector<int64_t>& message_ids) {
    Json::Array ids;
    for (auto id : message_ids) ids.push_back(Json(id));
    Json resp = bot_.call(
        Json::objectOf({{"@type", Json("viewMessages")},
                        {"chat_id", Json(chat_id)},
                        {"message_ids", Json(ids)},
                        {"force_read", Json(true)}}),
        30.0);
    return !resp.isNull() && !TdLibClient::isError(resp);
}


}  // namespace parlay
