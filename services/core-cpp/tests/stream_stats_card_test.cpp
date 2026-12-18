#include "stream_stats_card.hpp"
#include <cassert>
using namespace parlay;
int main() {
    auto idle = streamStatsCard(true, Json::parse(R"({"state":"idle","active":false})"));
    assert(!idle.poll && idle.text.find("No active voice call")!=std::string::npos);
    auto bad = streamStatsCard(false, Json{});
    assert(!bad.poll && bad.text.find("unavailable")!=std::string::npos);
    auto sample = streamStatsCard(true, Json::parse(R"({"state":"connected","active":true,"frames":400,"source_average_bps":128000,"opus_target_bps":192000,"pcm_bytes_per_sec":192000})"));
    assert(sample.poll && sample.text.find("128 kbps")!=std::string::npos);
    assert(sample.text.find("target: 192 kbps")!=std::string::npos && sample.text.find("400 frames · 1536 kbps")!=std::string::npos);
    assert(sample.text.find("wire bitrate: not exposed")!=std::string::npos);
    auto pause = streamStatsCard(true, Json::parse(R"({"state":"connected","paused":true})"));
    assert(!pause.poll && pause.text.find("Paused") != std::string::npos);
    assert(pause.text.find("container): unavailable") != std::string::npos);
}
