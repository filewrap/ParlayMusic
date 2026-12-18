#pragma once
#include "json.hpp"
#include <string>

namespace parlay {
struct StreamStatsCard {
    std::string text;
    bool poll;
};

inline StreamStatsCard streamStatsCard(bool ok, const Json& d) {
    const std::string head = "<b>Music stream</b>\n";
    const auto* state = d.find("state");
    if (!ok || !state || !state->isString())
        return {head + "Playback statistics are unavailable. Try /streamstats again.", false};
    const auto& s = state->asString();
    const auto* active = d.find("active");
    if (s == "idle" || (active && !active->asBool()))
        return {head + "No active voice call. Start a track to see its bitrates.", false};
    if (s == "failed" || s == "ended")
        return {head + (s == "failed" ? "Playback failed." : "Playback ended."), false};
    const auto* paused = d.find("paused");
    const bool onHold = paused && paused->asBool();
    auto rate = [&](const char* key) -> std::string {
        const auto* v = d.find(key);
        return v && v->isNumber() && v->asInt() > 0 ?
            std::to_string((v->asInt()+500)/1000) + " kbps" : "unavailable";
    };
    const auto* frames = d.find("frames");
    const auto n = frames ? frames->asInt() : 0;
    const auto* pcm = d.find("pcm_bytes_per_sec");
    std::string text = head + (onHold ? "Paused" : s != "connected" ? "Joining voice call" :
                               n == 0 ? "Waiting for the first audio frame" : "Voice call connected");
    text += "\nSource average (container): " + rate("source_average_bps");
    text += "\nOutgoing Opus target: " + rate("opus_target_bps");
    text += "\nTelegram wire bitrate: not exposed by the voice library";
    if (n > 0) {
        text += "\nPCM sent to encoder: " + std::to_string(n) + " frames";
        if (pcm && pcm->isNumber()) text += " · " + std::to_string(static_cast<int64_t>(pcm->asDouble()*8/1000+0.5)) + " kbps";
    }
    return {text, !onHold};
}
}
