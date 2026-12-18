// In-process smoke tests for the normal HTTP and Telegram chat policies.
#include <cassert>

#include "chat_authorization.hpp"
#include "core_api.hpp"

namespace {

struct Provider : parlay::VcStateProvider {
    bool nowPlaying(int64_t id, parlay::Json& out, std::string&) override {
        assert(id == -100);
        out = parlay::Json::parse(R"({"queue":[]})");
        return true;
    }
    bool queueList(int64_t, parlay::Json&, std::string&) override { return false; }
};

}  // namespace

int main() {
    using parlay::CoreApi;
    using parlay::HttpRequest;
    using parlay::Json;

    Provider engine;
    CoreApi health_only(engine);
    CoreApi local(engine, "fixture-token");
    assert(health_only.handle(HttpRequest{"GET", "/healthz", {}, {}, {}}).status == 200);
    const HttpRequest state{"GET", "/api/now-playing", {{"chat_id", "-100"}},
                            {{"x-parlay-token", "fixture-token"}}, {}};
    assert(local.handle(state).status == 200);
    assert(health_only.handle(state).status == 401);

    const auto member = Json::parse(R"({"@type":"chatMemberStatusMember"})");
    const auto group = Json::parse(
        R"({"type":{"@type":"chatTypeSupergroup","is_channel":false},"permissions":{"can_send_basic_messages":true}})");
    const auto standard = parlay::miniAppChatAccess(member, group);
    assert(standard.allows("history") && standard.allows("send"));
    assert(!standard.allows("members") && !standard.allows("delete"));

    const auto moderator = Json::parse(
        R"({"@type":"chatMemberStatusAdministrator","rights":{"can_delete_messages":true,"can_restrict_members":false}})");
    const auto restricted = Json::parse(
        R"({"@type":"chatMemberStatusRestricted","is_member":true,"permissions":{"can_send_basic_messages":false}})");
    assert(parlay::miniAppChatAccess(moderator, group).allows("delete"));
    assert(!parlay::miniAppChatAccess(moderator, group).allows("ban"));
    assert(parlay::miniAppChatAccess(restricted, group).allows("history"));
    assert(!parlay::miniAppChatAccess(restricted, group).allows("send"));
    assert(!parlay::miniAppChatAccess({}, group).allows("history"));
}
