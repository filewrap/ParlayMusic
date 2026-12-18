#pragma once

#include <string_view>

#include "json.hpp"

namespace parlay {

struct MiniAppChatAccess {
    bool member = false;
    bool members = false;
    bool send = false;
    bool remove = false;
    bool restrict = false;

    bool allows(std::string_view op) const {
        if (!member) return false;
        if (op == "history" || op == "read" || op == "react") return true;
        if (op == "members") return members;
        if (op == "send") return send;
        if (op == "delete") return remove;
        if (op == "ban" || op == "unban") return restrict;
        return false;
    }
};

inline bool chatFlag(const Json* object, const char* key) {
    if (auto* v = object ? object->find(key) : nullptr)
        return v->isBool() && v->asBool();
    return false;
}

inline MiniAppChatAccess miniAppChatAccess(const Json& status, const Json& chat) {
    auto* type = status.find("@type");
    const auto kind = type ? type->asString() : "";
    if (kind == "chatMemberStatusCreator" && chatFlag(&status, "is_member"))
        return {true, true, true, true, true};
    auto* chat_type = chat.find("type");
    const bool channel = chatFlag(chat_type, "is_channel");
    if (kind == "chatMemberStatusAdministrator") {
        auto* rights = status.find("rights");
        // Require the separate channel posting right. Without chat
        // metadata, deny posting rather than guessing the type.
        return {true, true,
                chat_type && (!channel || chatFlag(rights, "can_post_messages")),
                chatFlag(rights, "can_delete_messages"),
                chatFlag(rights, "can_restrict_members")};
    }
    const bool limited = kind == "chatMemberStatusRestricted";
    if (kind == "chatMemberStatusMember" || (limited && chatFlag(&status, "is_member"))) {
        const bool regular_send =
            chat_type && !channel && chatFlag(chat.find("permissions"), "can_send_basic_messages");
        return {true, false,
                regular_send && (!limited || chatFlag(status.find("permissions"), "can_send_basic_messages")),
                false, false};
    }
    return {};
}

}  // namespace parlay
