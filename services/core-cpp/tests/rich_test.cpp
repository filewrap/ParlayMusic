// rich_test.cpp — Step 1 rich tabak: pure rich JSON builders.
//
// Pins the exact TDLib JSON per message type (now-playing, queue,
// search, help, settings, room card, recommendation, live-voice
// status, errors, lyrics, charts), button styles/icons, badges,
// per-sender source gating (Html bots-only, assistant = Blocks),
// plain-text blocks, and the rich->classic downgrade. No TDLib, no
// network: everything here is a pure function of its inputs.
//
// Build (no libtdjson needed):
//   g++ -std=c++20 -I src tests/rich_test.cpp src/scram.cpp
//     src/json.cpp -o /tmp/rich_test && /tmp/rich_test
// Exit 0 = all checks pass.
#include <iostream>
#include <string>
#include <vector>

#include "rich_ui.hpp"

static int failures = 0;
#define CHECK(cond, msg)                                                    \
    do {                                                                    \
        if (cond) {                                                         \
            std::cout << "PASS " << msg << "\n";                           \
        } else {                                                            \
            std::cout << "FAIL " << msg << "\n";                           \
            ++failures;                                                     \
        }                                                                   \
    } while (0)

namespace {
using namespace parlay;

bool contains(const std::string& hay, const std::string& needle) {
    return hay.find(needle) != std::string::npos;
}
std::string dump(const rich_ui::RichCard& card, bool bot = true) {
    std::string err;
    Json j = card.message.buildContentForSender(bot, &err);
    if (j.isNull()) return "ERROR:" + err;
    return j.dump();
}
ui_texts::CardTrack track(const std::string& title) {
    ui_texts::CardTrack t;
    t.title = title;
    t.url = "https://example.invalid/t";
    t.duration = "3:24";
    t.requester = "Asha";
    t.source = "jiosaavn";
    t.token = "tok1";
    return t;
}
}  // namespace

int main() {
    // --- button styles: semantic mapping, always emitted -------------
    {
        InlineKeyboard kb = {
            {InlineButton::callback("Pause", "pl:player:pause:-1"),
             InlineButton::callback("Stop", "pl:player:stop:-1"),
             InlineButton::callback("Play Now", "pl:play:force:-1:tok"),
             InlineButton::callback("Join", "pl:room:join:1")},
            {InlineButton::link("Source", "https://example.invalid"),
             InlineButton::copy("Copy link", "https://example.invalid"),
             InlineButton::callback("⨯ Song", "pl:queue:del:-1:tok"),
             InlineButton::callback("Back", "pl:help:main")},
            {InlineButton::callback("1", "pl:search:1:42:tok"),
             InlineButton::callback("Cancel", "pl:dl:cancel:abc"),
             InlineButton::callback("Check Again", "pl:dl:retry:abc"),
             InlineButton::callback("Language", "pl:lang:select")
                 .styled(ButtonStyle::Default, 777)},
        };
        std::string j = rich::inlineKeyboardMarkupJson(kb).dump();
        CHECK(contains(j, "\"@type\":\"replyMarkupInlineKeyboard\""),
              "markup: replyMarkupInlineKeyboard");
        CHECK(contains(j, "\"@type\":\"inlineKeyboardButton\""),
              "markup: inlineKeyboardButton type");
        // Pause/PlayNow/Back(help main)/search pick = Primary (4)
        int primary = 0;
        for (size_t p = 0;
             (p = j.find("buttonStylePrimary", p)) != std::string::npos;
             ++p)
            ++primary;
        CHECK(primary == 4, "styles: Primary = play/pause/pick/main");
        CHECK(contains(j, "buttonStyleDanger"),
              "styles: Danger = stop/delete/cancel");
        CHECK(contains(j, "buttonStyleSuccess"),
              "styles: Success = join/retry");
        CHECK(contains(j, "buttonStyleLink"),
              "styles: Link = URL/copy");
        CHECK(contains(j, "buttonStyleDefault"),
              "styles: Default = rest, still emitted (no plain)");
        CHECK(contains(j, "\"icon_custom_emoji_id\":777"),
              "styles: icon emitted when configured");
        // Explicit style wins over inference.
        InlineButton b = InlineButton::callback("Stop", "pl:player:stop:-1",
                                                ButtonStyle::Success);
        CHECK(semanticButtonStyle(b) == ButtonStyle::Success,
              "styles: explicit style wins");
        // Every production keyboard builder emits styled buttons.
        std::string player = rich::inlineKeyboardMarkupJson(
                                 ui_texts::playerKeyboard(-1, false, false,
                                                         0, "tok", true,
                                                         10, 200))
                                 .dump();
        CHECK(contains(player, "buttonStylePrimary") &&
                  contains(player, "buttonStyleDanger") &&
                  contains(player, "buttonStyleSuccess"),
              "styles: player keyboard Primary/Danger/Success");
        std::string start = rich::inlineKeyboardMarkupJson(
                                ui_texts::startPmKeyboard(
                                    "parlaybot", "https://example.invalid",
                                    "", ""))
                                .dump();
        CHECK(contains(start, "buttonStyleLink") &&
                  contains(start, "buttonStyleDanger"),
              "styles: start keyboard Link + Delete Danger");
    }

    // --- badges: styled segment, no invented schema type -------------
    {
        std::string j = rich::rtBadge(rich::kBadgeLive).dump();
        CHECK(contains(j, "richTextMarked") && contains(j, " LIVE "),
              "badge: LIVE marked segment");
        CHECK(!contains(j, "badge"), "badge: no invented badge type");
        CHECK(rich::badgeHtml("QUEUED") == "<mark><b> QUEUED </b></mark>",
              "badge: HTML form");
    }

    // --- now playing ---------------------------------------------------
    {
        auto card = rich_ui::nowPlayingCard(
            track("Song &amp; Dance"), "", "fileid123", false,
            ui_texts::playerKeyboard(-1, false, false, 0, "tok1", true, 0,
                                    204),
            "<h2>Now Playing</h2>");
        std::string j = dump(card);
        CHECK(card.ok, "now-playing: builds");
        CHECK(contains(j, "\"@type\":\"inputMessageRichMessage\""),
              "now-playing: inputMessageRichMessage");
        CHECK(contains(j, "richMessageSourceBlocks"),
              "now-playing: Blocks source");
        CHECK(contains(j, "inputPageBlockPhoto"),
              "now-playing: media block");
        CHECK(contains(j, "richTextButton") &&
                  contains(j, "\"Now\"") && contains(j, "Playing") &&
                  contains(j, "Through") &&
                  !contains(j, "richTextMarked"),
              "now-playing: Playing [Now] Through [source] richTextButton nested, no highlight");
        CHECK(!contains(j, "inputPageBlockTable") &&
                  contains(j, "inputPageBlockDivider") &&
                  contains(j, "Clean sound") &&
                  !contains(j, "Details") &&
                  !contains(j, "inputPageBlockDetails"),
              "now-playing: minimal, divider + tagline, no table/details");
        CHECK(!card.keyboard.empty() && !contains(j, "Pause"),
              "now-playing: controls classic inline markup, badges nested only");
        CHECK(contains(j, "Song & Dance"),
              "now-playing: title unescaped for blocks");
        CHECK(!contains(j, "Song &amp; Dance"),
              "now-playing: no HTML entities in blocks");
        // Assistant sender: Blocks is valid.
        CHECK(!contains(dump(card, false), "ERROR"),
              "now-playing: assistant (Blocks) allowed");
    }

    // --- queue ---------------------------------------------------------
    {
        std::vector<ui_texts::CardTrack> up = {track("Next One"),
                                               track("Next Two")};
        auto card = rich_ui::queueCard(
            track("Now Song"), up, 2,
            ui_texts::queueKeyboard(-1, up, false, 0), "classic");
        std::string j = dump(card);
        CHECK(card.ok && contains(j, " QUEUED ") &&
                  contains(j, " LIVE ") &&
                  contains(j, "inputPageBlockTable") &&
                  contains(j, "Next Two"),
              "queue: QUEUED+LIVE badges + table");
    }

    // --- search ----------------------------------------------------------
    {
        std::vector<rich_ui::SearchRow> rows = {
            {1, "Alpha", "https://example.invalid/a", "Artist A", "3:00",
             false},
            {2, "Beta Live", "", "Artist B", "", true}};
        auto card = rich_ui::searchCard(
            "alpha", rows, 1, 1,
            ui_texts::searchKeyboard({{1, "pl:search:1:42:a"},
                                      {2, "pl:search:2:42:b"}}),
            "classic");
        std::string j = dump(card);
        CHECK(card.ok && contains(j, "inputPageBlockTable") &&
                  contains(j, "Alpha") && contains(j, " LIVE "),
              "search: table + live badge on live result");
    }

    // --- help / settings / lyrics: details collapsibles -----------------
    {
        auto help = rich_ui::helpCard(
            "Help Menu", "Browse by category.",
            {{"Public", "Play and queue."}, {"Admin", "Settings."}},
            ui_texts::helpMenuKeyboard(), ui_texts::kHelpMenu);
        std::string j = dump(help);
        CHECK(help.ok && contains(j, "inputPageBlockDetails") &&
                  contains(j, "Public"),
              "help: details sections");
        ui_texts::ChatSettings s;
        auto settings = rich_ui::settingsCard(
            "Chat Settings", {{"Group", "G"}, {"Group ID", "-1"}},
            "Note text.", ui_texts::settingsKeyboard(s), "classic");
        j = dump(settings);
        CHECK(settings.ok && contains(j, "inputPageBlockTable") &&
                  contains(j, "inputPageBlockDetails"),
              "settings: table + details note");
        auto lyrics = rich_ui::lyricsCard(
            "Song", "line one\nline two\n\nsecond stanza", "classic");
        j = dump(lyrics);
        CHECK(lyrics.ok && contains(j, "inputPageBlockDetails") &&
                  contains(j, "second stanza"),
              "lyrics: collapsible details");
    }

    // --- charts ---------------------------------------------------------
    {
        auto chart = rich_ui::chartCard(
            "Bot Statistics", {{"System", "Uptime: 1h"}, {"Bot", "Chats: 3"}},
            "classic");
        std::string j = dump(chart);
        CHECK(chart.ok && contains(j, "inputPageBlockTable") &&
                  contains(j, "Chats: 3"),
              "charts/stats: table");
    }

    // --- room / recommendation / live-voice / error ----------------------
    {
        auto room = rich_ui::roomCard("Evening Room", {"Asha", "Ravi"},
                                      "Song", "pl:room:join:1",
                                      "pl:room:leave:1", "classic");
        std::string j = dump(room);
        CHECK(room.ok && contains(j, " ROOM ") &&
                  contains(j, "inputPageBlockButtonRow") &&
                  contains(j, "buttonStyleSuccess") &&
                  contains(j, "buttonStyleDanger") &&
                  contains(j, "inputPageBlockTable"),
              "room: ROOM badge + Join Success/Leave Danger row + table");
        auto rec = rich_ui::recommendationCard(
            "Pick Song", "Artist", "Because you liked Alpha.", "fileid9",
            "pl:rec:play:1", "pl:rec:queue:1", "classic");
        j = dump(rec);
        CHECK(rec.ok && contains(j, " ML PICK ") &&
                  contains(j, "inputPageBlockPhoto") &&
                  contains(j, "inputPageBlockDetails") &&
                  contains(j, "buttonStylePrimary") &&
                  contains(j, "buttonStyleSuccess"),
              "recommendation: ML PICK + media + why-details + row");
        auto ml = rich_ui::mlRecsCard(
            "Mood: chill",
            {{1, "Song A", "Artist A", "Because you liked Alpha.",
              "0123456789abcdef"},
             {2, "Song B", "Artist B", "Fresh ears.", "fedcba9876543210"}},
            "classic");
        j = dump(ml);
        CHECK(ml.ok && contains(j, " ML PICK ") &&
                  contains(j, "inputPageBlockTable") &&
                  ml.keyboard[0][0].callback_data ==
                      "pl:ml:play:0123456789abcdef" &&
                  ml.keyboard[0][1].callback_data ==
                      "pl:ml:plus:0123456789abcdef" &&
                  ml.keyboard[0][2].callback_data ==
                      "pl:ml:minus:0123456789abcdef" &&
                  contains(j, "buttonStylePrimary") &&
                  contains(j, "buttonStyleSuccess") &&
                  contains(j, "buttonStyleDanger") &&
                  ml.keyboard.size() == 2,
              "ml recs: ML PICK + table + styled Play/+/-/Why rows");
        auto companion = rich_ui::companionCard(
            "Your week in music", {"42 plays this week."}, "classic");
        CHECK(companion.ok && contains(dump(companion), "42 plays"),
              "companion: digest card");
        auto live = rich_ui::liveVoiceStatusCard(
            true, {"Asha"}, "model-x", "voice-y", "classic");
        j = dump(live);
        CHECK(live.ok && contains(j, " LIVE ") &&
                  contains(j, "inputPageBlockTable") &&
                  contains(j, "running"),
              "live-voice: LIVE badge only + state table");
        auto idle = rich_ui::liveVoiceStatusCard(false, {}, "", "",
                                                 "classic");
        CHECK(!contains(dump(idle), " LIVE "),
              "live-voice: no badge when idle");
        auto err = rich_ui::errorCard("Service error", "backend down",
                                      "Code: ipc_down", "classic");
        j = dump(err);
        CHECK(err.ok && contains(j, "backend down") &&
                  contains(j, "inputPageBlockDetails"),
              "error: reason + details, no raw JSON");
    }

    // --- compass / membership / activity (step 5) -------------------------
    {
        rich_ui::CompassItem item;
        item.title = "Alpha";
        item.artist = "Artist";
        item.reason = "learned listening and feedback fit";
        item.source_url = "https://youtu.be/a";
        item.plus_callback = "pl:compass:fb:tokplus";
        item.minus_callback = "pl:compass:fb:tokminus";
        auto card = rich_ui::compassCard("Your hourly Compass picks",
                                         {item}, "classic");
        std::string j = dump(card);
        std::string kb = rich::inlineKeyboardMarkupJson(card.keyboard).dump();
        CHECK(card.ok && contains(j, "ML PICK") &&
                  !contains(j, "inputPageBlockTable") &&
                  !contains(j, "Why") && contains(j, "Alpha") &&
                  contains(j, "1. "),
              "compass: ML PICK badge + numbered picks, no Why table");
        CHECK(card.keyboard.size() == 1 &&
                  card.keyboard[0].size() == 2 &&
                  card.keyboard[0][0].text == "-" &&
                  card.keyboard[0][1].text == "+" &&
                  card.keyboard[0][0].callback_data ==
                      "pl:compass:fb:tokminus" &&
                  card.keyboard[0][1].callback_data ==
                      "pl:compass:fb:tokplus" &&
                  contains(kb, "buttonStyleDanger") &&
                  contains(kb, "buttonStyleSuccess"),
              "compass: plain -/+ markup feedback per pick");
        auto member = rich_ui::membershipCard("added", "Group", -1001,
                                              "kailashhh", 7, "classic");
        j = dump(member);
        CHECK(member.ok && contains(j, "added to Group (-1001)") &&
                  contains(j, "kailashhh (7)"),
              "membership: added card names chat + adder");
        auto unknown = rich_ui::membershipCard("added", "Group", -1001,
                                               "", 0, "classic");
        CHECK(contains(dump(unknown), "adder could not be determined"),
              "membership: unknown adder said plainly");
        auto removed = rich_ui::membershipCard("removed", "Group", -1001,
                                               "", 0, "classic");
        CHECK(contains(dump(removed), "left or was removed"),
              "membership: removed card");
        auto activity = rich_ui::activityCard(
            true,
            "Voice chat active; account joined; media transport "
            "connected.",
            {{"Call", "active"}, {"Account", "joined"}}, "classic");
        j = dump(activity);
        CHECK(activity.ok && contains(j, " LIVE ") &&
                  contains(j, "inputPageBlockTable") &&
                  contains(j, "media transport connected"),
              "activity: LIVE badge + status line + table");
    }

    // --- addMedia (HTML source, bot only) --------------------------------
    {
        auto card = rich_ui::htmlPhotoCard("<h1>Parlay</h1>", "fileid1",
                                           InlineKeyboard{}, "classic");
        std::string j = dump(card);
        CHECK(card.ok && contains(j, "richMessageSourceHtml") &&
                  contains(j, "inputRichMessageMedia") &&
                  contains(j, "\"id\":\"cover\""),
              "addMedia: declared media in HTML source");
        CHECK(contains(dump(card, false), "bots-only"),
              "per-sender: Html refused for assistant");
    }

    // --- plain reply() text -> blocks, both senders ----------------------
    {
        auto m = rich::plainTextMessage("Nothing is playing.\n\nTry /play.");
        std::string err;
        Json bot = m.buildContentForSender(true, &err);
        Json assistant = m.buildContentForSender(false, &err);
        CHECK(!bot.isNull() && !assistant.isNull() &&
                  contains(bot.dump(), "richMessageSourceBlocks") &&
                  contains(bot.dump(), "Nothing is playing."),
              "plain: blocks valid for bot and assistant");
        auto html = rich::RichMessage::fromHtml("<h1>Hi</h1>");
        CHECK(html.buildContentForSender(false, &err).isNull() &&
                  contains(err, "richMessageSourceBlocks"),
              "per-sender: Html gate error names Blocks");
        CHECK(!html.buildContentForSender(true, &err).isNull(),
              "per-sender: Html allowed for bot");
    }

    // --- rich -> classic downgrade ---------------------------------------
    {
        std::string classic = rich::downgradeRichHtmlForClassic(
            "<h2>Title</h2><p>Body <b>bold</b></p>"
            "<details><summary>More</summary>hidden</details>"
            "<table><tr><td>A</td><td>1</td></tr></table>"
            "<mark> LIVE </mark>");
        CHECK(contains(classic, "<b>Title</b>") &&
                  contains(classic, "<b>bold</b>") &&
                  contains(classic, "hidden") &&
                  contains(classic, "A · 1") &&
                  !contains(classic, "<h2") &&
                  !contains(classic, "<details") &&
                  !contains(classic, "<table") &&
                  !contains(classic, "<mark"),
              "fallback: rich HTML downgrades to classic-safe");
        CHECK(rich::hasRichOnlyMarkup("<h2>x</h2>") &&
                  !rich::hasRichOnlyMarkup("<b>x</b>"),
              "fallback: rich-only markup detection");
        CHECK(rich::stripRichHtml("<b>A &amp; B</b>") == "A & B",
              "fallback: strip to plain text");
    }

    // --- buttonRow link-style schema constraint ---------------------------
    {
        rich::RichMessage m = rich::RichMessage::fromBlocks();
        std::string err;
        bool ok = m.buttonRow(
            {rich::RichButton::link("Open", "https://example.invalid"),
             rich::RichButton::callback("Play", "pl:rec:play:1",
                                        ButtonStyle::Primary)},
            "", &err);
        std::string j = m.buildContent(&err).dump();
        CHECK(ok && contains(j, "inputPageBlockButtonRow") &&
                  contains(j, "buttonStylePrimary") &&
                  contains(j, "buttonStyleDefault"),
              "buttonRow: Link URL downgrades to Default (callback-only)");
    }

    // --- expandable quote field (flagged, pinned as-is) -------------------
    {
        rich::RichMessage m = rich::RichMessage::fromBlocks();
        std::string err;
        m.expandableQuote(rich::rtPlain("long text"), Json(), &err);
        std::string j = m.buildContent(&err).dump();
        CHECK(contains(j, "inputPageBlockExpandableBlockQuote") &&
                  contains(j, "\"text\":"),
              "expandable quote: current text field pinned (step0 flag)");
    }

    std::cout << (failures == 0 ? "ALL PASS\n" : "FAILURES\n");
    return failures == 0 ? 0 : 1;
}
