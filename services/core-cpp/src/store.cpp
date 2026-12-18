// store.cpp — JSON-file-only core store (Phase 4, Q1: the old
// database wire-protocol clients were deleted; the JSON file is
// the core's only durable store — see store.hpp).
#include "store.hpp"

#include <cerrno>
#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <unistd.h>
#include <vector>

#include "json.hpp"

namespace parlay {

// --- Store -----------------------------------------------------------------
// Key inventory (what state.json holds; the same list is in
// store.hpp). BOOT / EPHEMERAL keys — the core needs these with the
// backend down or before it is up, so they stay in the JSON file:
//   sudoers, chats, users, bl_users, bl_chats (sets seeded from env
//     + learned at runtime; the dispatcher gates on them per command)
//   auth:<user_id> (sets: per-chat authorized users)
//   shareblocked (set: reported share senders, legacy global),
//   shareblockpair (set: "<reporter>:<reported>" pair blocks),
//   sharehist (set: share log/feedback/report dedup history)
//   maintenance, maint_reason (kv: owner maintenance mode + reason)
//   logger_on (kv: log-channel mirroring toggle)
//   call:<chat_id> (kv: active-call markers; keys("call:") counts
//     them for the /stats card)
//   card:<chat_id> (kv: last now-playing card id + photo/text kind,
//     so callback edits use the right edit method)
//   chat_title:<chat_id> (kv: cached chat titles for the settings
//     panel header)
//   cleared:<...> (kv: per-chat clear markers)
//   searchmsg:, searchcool:, search:, inlinesearch: (kv: transient
//     inline-search state — message ids, cooldowns, tokens),
//     last_chat:<user_id> (kv: last chat an inline query came from)
//   panelmsg:, paneluser: (kv: transient UI-panel state)
//   dlrun:, dlset:, dlpick:, dlgo:, dlretry:, dlset_tpl_pending:
//     (kv: transient download state — run records, format picks,
//     collection go-ahead, not-available retry, pending templates)
//   sharetarget:, sharetok:, sharelink:, sharefb: (kv: transient
//     share-link state)
//   vote:<track_id> (kv: transient vote state — which chat opened it)
//   dlsrv: (kv: download-server pick)
//   last_requester_name:, last_requester_id: (kv: last track
//     requester, for the now-playing card)
//   autoleave (kv: auto-leave toggle)
//   + the in-memory TTL admin cache (cacheGet/cacheSet; never
//     persisted).
// SETTINGS live in backend bbolt (chat.settings) — the 15 keys are
// NEVER duplicated here (Q7 rewire, Phase 6: Dispatcher::settingsFor
// fetches them over UDS and caches the snapshot in memory only).
// Per-chat RUNTIME fields with no backend home live under the
// "chatrt:" hash — loop, speed, bass, muted, volume, rtmp_url,
// rtmp_key, cplay, last_track — core-voice session + routing state,
// not settings. The legacy "chat:" hash is a read-only fallback for
// those runtime fields (pre-rewire values survive the upgrade);
// nothing writes it. The chat-level logger_on field was dead (never
// written) and was dropped in the rewire; only the global logger_on
// key above remains.
// DELETED in Phase 4 (Q1): the autoplay:<chat_id> kv was write-only
// (never read anywhere — the autoplay flag is read from the
// chat:<chat_id> hash) and duplicated the hash field; its writes
// were removed from dispatcher.cpp.
Store::Store(const Config& cfg) : cfg_(cfg) {
    backend_ = "file";
    std::string dir = cfg.data_dir.empty() ? "data" : cfg.data_dir;
    std::error_code ec;
    std::filesystem::create_directories(dir, ec);
    file_path_ = dir + "/state.json";
    if (ec || !fileLoad()) {
        std::cerr << "[store] refusing to overwrite unreadable state: "
                  << file_path_ << "\n";
        backend_ = "unavailable";
    }
    std::cout << "[store] backend=" << backend_ << " path=" << file_path_
              << "\n";
}

bool Store::fileLoad() {
    std::error_code ec;
    const auto status = std::filesystem::symlink_status(file_path_, ec);
    if (status.type() == std::filesystem::file_type::not_found) return true;
    if (ec || !std::filesystem::is_regular_file(status)) return false;
    try {
        std::ifstream f(file_path_);
        if (!f) return false;
        std::string content((std::istreambuf_iterator<char>(f)),
                            std::istreambuf_iterator<char>());
        if (f.bad()) return false;
        const auto root = Json::parse(content);
        if (!root.isObject()) return false;
        decltype(file_kv_) kvs;
        decltype(file_sets_) sets;
        decltype(file_hashes_) hashes;
        if (const Json* kv = root.find("kv")) {
            if (!kv->isObject()) return false;
            for (const auto& [k, v] : kv->asObject()) {
                if (!v.isString()) return false;
                kvs[k] = v.asString();
            }
        }
        if (const Json* all_sets = root.find("sets")) {
            if (!all_sets->isObject()) return false;
            for (const auto& [k, a] : all_sets->asObject()) {
                if (!a.isArray()) return false;
                for (const auto& el : a.asArray()) {
                    if (!el.isString()) return false;
                    sets[k].insert(el.asString());
                }
            }
        }
        if (const Json* all_hashes = root.find("hashes")) {
            if (!all_hashes->isObject()) return false;
            for (const auto& [k, h] : all_hashes->asObject()) {
                if (!h.isObject()) return false;
                for (const auto& [field, v] : h.asObject()) {
                    if (!v.isString()) return false;
                    hashes[k][field] = v.asString();
                }
            }
        }
        file_kv_.swap(kvs);
        file_sets_.swap(sets);
        file_hashes_.swap(hashes);
        return true;
    } catch (...) {
        return false;
    }
}

void Store::fileSave() {
    if (!ok()) return;
    Json kv = Json::objectOf({});
    for (auto& [k, v] : file_kv_) kv.set(k, Json(v));
    Json sets = Json::objectOf({});
    for (auto& [k, s] : file_sets_) {
        Json::Array arr;
        for (auto& m : s) arr.push_back(Json(m));
        sets.set(k, Json(arr));
    }
    Json hashes = Json::objectOf({});
    for (auto& [k, h] : file_hashes_) {
        Json obj = Json::objectOf({});
        for (auto& [f, v] : h) obj.set(f, Json(v));
        hashes.set(k, obj);
    }
    Json root = Json::objectOf(
        {{"kv", kv}, {"sets", sets}, {"hashes", hashes}});
    const auto data = root.dump();
    const auto pattern = file_path_ + ".tmp.XXXXXX";
    std::vector<char> tmp(pattern.begin(), pattern.end());
    tmp.push_back(0);
    int fd = ::mkstemp(tmp.data());
    if (fd < 0) {
        std::cerr << "[store] cannot stage state.json (previous state kept)\n";
        return;
    }
    size_t offset = 0;
    while (offset < data.size()) {
        const auto n = ::write(fd, data.data() + offset, data.size() - offset);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) break;
        offset += static_cast<size_t>(n);
    }
    bool ready = offset == data.size() && ::fsync(fd) == 0;
    if (::close(fd) != 0) ready = false;

    if (!ready || ::rename(tmp.data(), file_path_.c_str()) != 0) {
        ::unlink(tmp.data());
        std::cerr << "[store] cannot persist state.json (previous state kept)\n";
    }
}

std::optional<std::string> Store::get(const std::string& key) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    auto it = file_kv_.find(key);
    if (it == file_kv_.end()) return std::nullopt;
    return it->second;
}

void Store::set(const std::string& key, const std::string& value) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    file_kv_[key] = value;
    fileSave();
}

void Store::del(const std::string& key) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    file_kv_.erase(key);
    fileSave();
}

void Store::setExpiring(const std::string& key, const std::string& value,
                        int ttl_sec) {
    int64_t exp = std::chrono::duration_cast<std::chrono::seconds>(
                      std::chrono::system_clock::now().time_since_epoch())
                      .count() +
                  ttl_sec;
    set(key, "exp:" + std::to_string(exp) + "\n" + value);
}

std::optional<std::string> Store::getExpiring(const std::string& key) {
    auto raw = get(key);
    if (!raw) return std::nullopt;
    int64_t now = std::chrono::duration_cast<std::chrono::seconds>(
                      std::chrono::system_clock::now().time_since_epoch())
                      .count();
    if (raw->rfind("exp:", 0) == 0) {
        size_t nl = raw->find('\n');
        if (nl != std::string::npos) {
            int64_t exp = 0;
            try {
                exp = std::stoll(raw->substr(4, nl - 4));
            } catch (...) {
                exp = 0;
            }
            if (exp > now) return raw->substr(nl + 1);
        }
    }
    del(key);  // expired or legacy non-expiring entry
    return std::nullopt;
}

std::set<std::string> Store::smembers(const std::string& key) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    auto it = file_sets_.find(key);
    if (it == file_sets_.end()) return {};
    return it->second;
}

void Store::sadd(const std::string& key, const std::string& member) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    file_sets_[key].insert(member);
    fileSave();
}

void Store::srem(const std::string& key, const std::string& member) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    file_sets_[key].erase(member);
    fileSave();
}

bool Store::sismember(const std::string& key, const std::string& member) {
    return smembers(key).count(member) > 0;
}

std::optional<std::string> Store::hget(const std::string& key,
                                       const std::string& field) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    auto it = file_hashes_.find(key);
    if (it == file_hashes_.end()) return std::nullopt;
    auto fit = it->second.find(field);
    if (fit == it->second.end()) return std::nullopt;
    return fit->second;
}

void Store::hset(const std::string& key, const std::string& field,
                 const std::string& value) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    file_hashes_[key][field] = value;
    fileSave();
}

void Store::hdel(const std::string& key, const std::string& field) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    file_hashes_[key].erase(field);
    fileSave();
}

std::map<std::string, std::string> Store::hgetall(const std::string& key) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    auto it = file_hashes_.find(key);
    if (it == file_hashes_.end()) return {};
    return it->second;
}

std::vector<std::string> Store::keys(const std::string& prefix) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    std::vector<std::string> out;
    for (auto& [k, _] : file_kv_)
        if (k.rfind(prefix, 0) == 0) out.push_back(k);
    return out;
}

std::optional<std::string> Store::cacheGet(const std::string& key) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    auto it = mem_cache_.find(key);
    if (it == mem_cache_.end()) return std::nullopt;
    if (std::chrono::steady_clock::now() > it->second.second) {
        mem_cache_.erase(it);
        return std::nullopt;
    }
    return it->second.first;
}

void Store::cacheSet(const std::string& key, const std::string& value,
                     int ttl_sec) {
    std::lock_guard<std::recursive_mutex> lk(mu_);
    mem_cache_[key] = {value, std::chrono::steady_clock::now() +
                                  std::chrono::seconds(ttl_sec)};
}

}  // namespace parlay
