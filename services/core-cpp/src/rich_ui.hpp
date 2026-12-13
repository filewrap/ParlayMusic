// rich_ui.hpp — production Rich Message cards (DESIGN-UNIFY §4).
//
// This is where the rich engine's previously-unused surface
// (tables, details/collapsibles, styled button rows, media blocks,
// badges) is wired into production UI:
//   tables      — queue, search results, charts/stats, settings,
//                 now-playing facts, room members, live-voice state
//   details     — lyrics, help sections, settings notes
//   button rows — room join/leave, recommendation play/queue
//   media       — now-playing / recommendation photo blocks
//   badges      — LIVE / QUEUED / ML PICK / ROOM (rich::rtBadge;
//                 no schema badge type exists, none is invented)
//
// Every builder returns a RichCard: the blocks-source RichMessage
// (valid for bot AND assistant senders), the classic HTML equivalent
// for the rich->classic fallback, and the reply-markup keyboard
// (styled via semanticButtonStyle at emission). Pure JSON building:
// no TDLib, no network — tests/rich_test.cpp pins the JSON per
// message type without libtdjson.
//
// Room / recommendation / live-voice cards are built here ahead of
// their surfaces (unification steps 3/4/6 land those); the builders
// and their JSON are pinned now so those steps are born rich.
#pragma once

#include <algorithm>
#include <cstdint>
#include <string>
#include <utility>
#include <vector>

#include "rich_message.hpp"
#include "ui_texts.hpp"

namespace parlay::rich_ui {

struct RichCard {
    rich::RichMessage message = rich::RichMessage::fromBlocks();
    std::string classic_html;  // fallback equivalent (classic HTML)
    InlineKeyboard keyboard;   // reply markup (may be empty)
    bool ok = false;           // false: builder failed, use classic
    std::string error;
};

using rich::RichMessage;

namespace detail {

inline RichMessage::TableCell cell(const std::string& text,
                                   bool header = false) {
    RichMessage::TableCell c;
    c.text = rich::rtPlain(text);
    c.is_header = header;
    return c;
}
inline RichMessage::TableCell cellRt(Json text, bool header = false) {
    RichMessage::TableCell c;
    c.text = std::move(text);
    c.is_header = header;
    return c;
}
// ui_texts CardTrack fields are HTML-escaped; blocks take raw text.
inline std::string raw(const std::string& escaped) {
    // Engines pre-encode some fields ("Vishal &amp; Shekhar"), then
    // htmlEscape encodes again; decode until stable (max 3 passes)
    // so blocks never show a literal &amp;.
    std::string out = escaped;
    for (int i = 0; i < 3; ++i) {
        std::string next = rich::htmlUnescape(out);
        if (next == out) break;
        out = next;
    }
    return out;
}
inline Json trackRt(const ui_texts::CardTrack& t) {
    Json title = rich::rtPlain(raw(t.title));
    if (!t.url.empty()) title = rich::rtUrl(title, t.url);
    return title;
}
inline Json paraBlock(const Json& text) {
    return Json::objectOf({
        {"@type", Json("inputPageBlockParagraph")},
        {"text", text},
    });
}
inline bool addTable(RichCard& card, const std::string& caption,
                     std::vector<std::vector<RichMessage::TableCell>> rows,
                     bool striped = true) {
    return card.message.table(
        caption.empty() ? Json() : rich::rtPlain(caption), rows, true,
        striped, true, &card.error);
}
inline bool addDetails(RichCard& card, const std::string& header,
                       const std::vector<std::string>& paragraphs,
                       bool open = false) {
    std::vector<Json> blocks;
    for (const auto& p : paragraphs)
        if (!p.empty()) blocks.push_back(paraBlock(rich::rtPlain(p)));
    if (blocks.empty()) blocks.push_back(paraBlock(rich::rtPlain("")));
    return card.message.details(rich::rtBold(rich::rtPlain(header)),
                                blocks, open, &card.error);
}

}  // namespace detail

// --- Now playing ---------------------------------------------------------
// Photo block (when a usable local/remote thumb exists) + LIVE badge
// + facts table. Controls stay on the styled reply-markup keyboard
// (playerKeyboard) so callback routing/edit-in-place is unchanged.
inline RichCard nowPlayingCard(const ui_texts::CardTrack& track,
                               const std::string& state_line,
                               const std::string& thumb,
                               bool paused, InlineKeyboard kb,
                               const std::string& classic_html) {
    // Minimal layout (user order 2026-12-12, Stormify reference):
    // big thumbnail, Playing heading + Now nested-button badge,
    // "Track : duration", requester nested profile button, small
    // quality line, divider, one tagline. Facts (artist/source/
    // up next) are minimal lines in the card, no Details block.
    RichCard card;
    card.classic_html = classic_html;
    // Classic inline markup buttons (user order 2026-12-12):
    // nested rich buttons only for ordered badges/profile.
    card.keyboard = {};  // filled below, progress row dropped
    bool built = true;
    if (!thumb.empty() && rich::isUsableInputFile(thumb))
        built = card.message.photoBlock(thumb, rich::rtPlain(""), Json(),
                                        false, &card.error);
    if (built && !state_line.empty())
        built = card.message.paragraph(
            rich::rtPlain(rich::stripRichHtml(state_line)), &card.error);
    if (built) {
        // ONE heading line (user order 2026-12-13): Playing [Now]
        // Through [YouTube] — nested richTextButton chips inside
        // the heading RichText itself, not a separate line below.
        // "Through" is plain text, NOT a button.
        std::vector<Json> parts;
        parts.push_back(rich::rtPlain(
            paused ? "Playing \u2014 Paused " : "Playing "));
        Json now_btn = rich::rtButton(
            rich::RichButton::callback(rich::kBadgeNow, "pl:noop",
                                       ButtonStyle::Primary),
            &card.error);
        if (now_btn.isNull()) {
            built = false;
        } else {
            parts.push_back(std::move(now_btn));
            if (!ui_texts::sourceLabel(track.source).empty()) {
                parts.push_back(rich::rtPlain(" Through "));
                Json src_btn = rich::rtButton(
                    rich::RichButton::callback(
                        ui_texts::sourceLabel(track.source), "pl:noop",
                        ButtonStyle::Success),
                    &card.error);
                if (src_btn.isNull())
                    built = false;
                else
                    parts.push_back(std::move(src_btn));
            }
            if (built)
                built = card.message.heading(
                    2, rich::rtTexts(std::move(parts)), &card.error);
        }
    }
    // Connected feel (user order 2026-12-13): L-connector into the
    // track line, bullet into the artist line below it. Integrated
    // into existing paragraphs, no extra block/gap added.
    if (built)
        built = card.message.paragraph(
            rich::rtTexts(
                {rich::rtPlain("\u2570\u2500 "),
                 rich::rtBold(rich::rtTexts(
                     {detail::trackRt(track),
                      rich::rtPlain(" : " + track.duration +
                                    (track.from_autoplay
                                         ? " \u00B7 Autoplaying"
                                         : ""))}))}),
            &card.error);
    if (built && !track.artist.empty())
        built = card.message.paragraph(
            rich::rtTexts(
                {rich::rtPlain("   \u2022 "),
                 rich::rtItalic(
                     rich::rtPlain(detail::raw(track.artist)))}),
            &card.error);
    if (built && !track.from_autoplay && track.requester_id != 0) {
        // Profile button small: name + icon only, username
        // stripped (user order 2026-12-13).
        std::string profile = detail::raw(track.requester);
        auto at = profile.rfind(" (@");
        if (at != std::string::npos && !profile.empty() &&
            profile.back() == ')')
            profile = profile.substr(0, at);
        Json profile_btn = rich::rtButton(
            rich::RichButton::link(
                "\u25C9 " + profile,
                "tg://user?id=" + std::to_string(track.requester_id),
                ButtonStyle::Default),
            &card.error);
        if (profile_btn.isNull())
            built = false;
        else
            built = card.message.paragraph(std::move(profile_btn),
                                           &card.error);
    } else if (built && !track.from_autoplay && !track.requester.empty())
        built = card.message.paragraph(
            rich::rtPlain(detail::raw(track.requester)), &card.error);
    // No Details section (user order 2026-12-12): quality, source
    // and up-next are minimal lines directly in the card.
    if (built && !track.quality_line.empty())
        built = card.message.paragraph(
            rich::rtTexts({rich::rtBold(rich::rtPlain("Quality: ")),
                           rich::rtPlain(track.quality_line)}),
            &card.error);
    if (built && !track.next_title.empty())
        built = card.message.paragraph(
            rich::rtTexts(
                {rich::rtBold(rich::rtPlain("Up next: ")),
                 rich::rtPlain(detail::raw(track.next_title))}),
            &card.error);
    if (built) built = card.message.paragraph(rich::rtPlain(" "), &card.error);
    if (built) built = card.message.divider(&card.error);
    if (built)
        built = card.message.pullQuote(
            rich::rtItalic(rich::rtPlain(
                "Clean sound, straight to the voice chat.")),
            Json(), &card.error);
    // Playing controls: classic inline markup, progress row dropped.
    for (const auto& row : kb) {
        if (row.size() == 1 &&
            row[0].callback_data.find(":progress:") !=
                std::string::npos)
            continue;
        card.keyboard.push_back(row);
    }
    card.ok = built;
    return card;
}

// --- Queue ---------------------------------------------------------------
// LIVE now-playing line + QUEUED badge + up-next table. Delete
// buttons stay on the styled reply-markup keyboard (queueKeyboard).
inline RichCard queueCard(const ui_texts::CardTrack& now,
                          const std::vector<ui_texts::CardTrack>& up_next,
                          std::size_t total_up_next, InlineKeyboard kb,
                          const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    // Classic inline markup buttons (user order 2026-12-12):
    // nested rich buttons only for ordered badges/profile.
    card.keyboard = kb;
    bool built = card.message.heading(
        2,
        rich::rtTexts({rich::rtPlain("Current Queue "),
                       rich::rtBadge(rich::kBadgeQueued)}),
        &card.error);
    if (built)
        built = card.message.paragraph(
            rich::rtTexts({rich::rtBadge(rich::kBadgeLive),
                           rich::rtPlain(" "),
                           detail::trackRt(now),
                           rich::rtPlain(" — " + now.duration + " — " +
                                         detail::raw(now.requester))}),
            &card.error);
    if (built && up_next.empty())
        built = card.message.paragraph(
            rich::rtItalic(rich::rtPlain("No more songs in queue.")),
            &card.error);
    if (built && !up_next.empty()) {
        std::vector<std::vector<RichMessage::TableCell>> rows;
        rows.push_back({detail::cell("#", true),
                        detail::cell("Track", true),
                        detail::cell("Duration", true),
                        detail::cell("By", true)});
        int i = 0;
        for (const auto& t : up_next) {
            rows.push_back({detail::cell(std::to_string(++i)),
                            detail::cellRt(detail::trackRt(t)),
                            detail::cell(t.duration),
                            detail::cell(detail::raw(t.requester))});
        }
        built = detail::addTable(
            card,
            "Up Next • " + std::to_string(total_up_next) + " tracks",
            std::move(rows));
    }
    card.ok = built;
    return card;
}

// --- Search results --------------------------------------------------------
struct SearchRow {
    int n = 0;
    std::string title;     // raw
    std::string url;
    std::string artists;   // raw
    std::string duration;  // "" = unknown
    bool is_live = false;
};
inline RichCard searchCard(const std::string& query,
                           const std::vector<SearchRow>& rows, int page,
                           int total_pages, InlineKeyboard kb,
                           const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    // Classic inline markup buttons (user order 2026-12-12):
    // nested rich buttons only for ordered badges/profile.
    card.keyboard = kb;
    bool built = card.message.heading(
        2, rich::rtPlain("Search Results for " + query), &card.error);
    if (built) {
        std::vector<std::vector<RichMessage::TableCell>> table;
        table.push_back({detail::cell("#", true),
                         detail::cell("Track", true),
                         detail::cell("By", true),
                         detail::cell("Duration", true)});
        for (const auto& r : rows) {
            Json title = rich::rtPlain(r.title);
            if (!r.url.empty()) title = rich::rtUrl(title, r.url);
            Json title_cell = r.is_live
                                  ? rich::rtTexts(
                                        {title, rich::rtPlain(" "),
                                         rich::rtBadge(rich::kBadgeLive)})
                                  : title;
            table.push_back(
                {detail::cell(std::to_string(r.n)),
                 detail::cellRt(std::move(title_cell)),
                 detail::cell(r.artists),
                 detail::cell(r.is_live ? "Live"
                                        : (r.duration.empty()
                                               ? "N/A"
                                               : r.duration))});
        }
        built = detail::addTable(card, "", std::move(table));
    }
    if (built)
        built = card.message.footer(
            rich::rtItalic(rich::rtPlain(
                "Tap a number below to stream it." +
                (total_pages > 1
                     ? " Page " + std::to_string(page) + " of " +
                           std::to_string(total_pages) + "."
                     : ""))),
            &card.error);
    card.ok = built;
    return card;
}

// --- Help ------------------------------------------------------------------
// Heading + intro + one collapsible details section per topic group.
inline RichCard helpCard(
    const std::string& title, const std::string& intro,
    const std::vector<std::pair<std::string, std::string>>& sections,
    InlineKeyboard kb, const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    // Classic inline markup buttons (user order 2026-12-12):
    // nested rich buttons only for ordered badges/profile.
    card.keyboard = kb;
    bool built = card.message.heading(1, rich::rtPlain(title), &card.error);
    if (built && !intro.empty())
        built = card.message.paragraph(rich::rtPlain(intro), &card.error);
    for (const auto& [header, body] : sections) {
        if (!built) break;
        built = detail::addDetails(card, header, {body});
    }
    card.ok = built;
    return card;
}

// --- Settings --------------------------------------------------------------
// Facts table + collapsible note; toggles stay on the styled
// reply-markup keyboard (settingsKeyboard).
inline RichCard settingsCard(
    const std::string& title,
    const std::vector<std::pair<std::string, std::string>>& rows,
    const std::string& note, InlineKeyboard kb,
    const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    // Classic inline markup buttons (user order 2026-12-12):
    // nested rich buttons only for ordered badges/profile.
    card.keyboard = kb;
    bool built = card.message.heading(2, rich::rtPlain(title), &card.error);
    if (built) {
        std::vector<std::vector<RichMessage::TableCell>> table;
        for (const auto& [k, v] : rows)
            table.push_back({detail::cell(k, true), detail::cell(v)});
        if (!table.empty())
            built = detail::addTable(card, "", std::move(table), false);
    }
    if (built && !note.empty())
        built = detail::addDetails(card, "About these settings", {note});
    card.ok = built;
    return card;
}

// --- Settings page ---------------------------------------------------------
// Paginated settings (user order 2026-12-12): heading, group +
// page line, then the page's five settings each as bold label +
// short explanation. Controls are classic inline buttons.
inline RichCard settingsPageCard(const std::string& title,
                                const ui_texts::ChatSettings& s,
                                int page, InlineKeyboard kb,
                                const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    card.keyboard = kb;
    page = ui_texts::clampSettingsPage(page);
    bool built = card.message.heading(2, rich::rtPlain("Chat Settings"),
                                      &card.error);
    if (built)
        built = card.message.paragraph(
            rich::rtTexts(
                {rich::rtBold(rich::rtPlain("Group: ")),
                 rich::rtPlain(title),
                 rich::rtPlain("  \u00B7  Page " +
                               std::to_string(page + 1) + "/" +
                               std::to_string(
                                   ui_texts::settingsPageCount()))}),
            &card.error);
    auto entries = ui_texts::settingsEntries(s);
    size_t begin =
        static_cast<size_t>(page * ui_texts::kSettingsPerPage);
    size_t end = std::min(begin + ui_texts::kSettingsPerPage,
                          entries.size());
    for (size_t i = begin; built && i < end; ++i)
        built = card.message.paragraph(
            rich::rtTexts(
                {rich::rtBold(rich::rtPlain(entries[i].label + ": ")),
                 rich::rtPlain(entries[i].explain)}),
            &card.error);
    card.ok = built;
    return card;
}

// --- Audio Quality -----------------------------------------------------------
// Heading + ON badges as nested inline buttons (inputPageBlock
// ButtonRow chips — the only badge construct TDLib rich schema
// renders; there is no badge type, highlight is forbidden),
// OFF settings clearly listed, bold facts table, explainable
// dropdown. Controls stay on the one-per-row reply keyboard.
inline RichCard qualityCard(const ui_texts::QualityInfo& q,
                            InlineKeyboard kb,
                            const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    // Classic inline markup buttons (user order 2026-12-12):
    // nested rich buttons only for ordered badges/profile.
    card.keyboard = kb;
    bool built = card.message.heading(2, rich::rtPlain("Audio Quality"),
                                      &card.error);
    std::vector<rich::RichButton> badges;
    auto badge = [&](const std::string& label, bool on) {
        if (on)
            badges.push_back(rich::RichButton::callback(
                label + " ON", "pl:noop", ButtonStyle::Success));
    };
    badge("DSP", q.dsp_enabled);
    badge("VBR", q.effective.vbr);
    badge("FEC", q.effective.fec);
    badge("DTX", q.effective.dtx);
    if (built && !badges.empty())
        built = card.message.buttonRow(badges, "left", &card.error);
    std::string offs;
    auto off = [&](const std::string& label, bool on) {
        if (!on) offs += (offs.empty() ? "" : "  \u00B7  ") + label + " OFF";
    };
    off("DSP", q.dsp_enabled);
    off("VBR", q.effective.vbr);
    off("FEC", q.effective.fec);
    off("DTX", q.effective.dtx);
    if (built && !offs.empty())
        built = card.message.paragraph(rich::rtBold(rich::rtPlain(offs)),
                                       &card.error);
    // Explanation bullets above the values, always visible
    // (user order 2026-12-12), one short line each.
    static const char* kQualityBullets[] = {
        "\u2022 DSP \u2014 audio processing on/off; off ignores the rest.",
        "\u2022 Bitrate \u2014 data per second; higher is clearer.",
        "\u2022 Frame size \u2014 chunk length in ms; 20ms is balanced.",
        "\u2022 Complexity \u2014 encoder effort; 10 is best quality.",
        "\u2022 VBR \u2014 variable rate, better quality per data.",
        "\u2022 FEC \u2014 repair data for weak networks.",
        "\u2022 DTX \u2014 sends less during silence.",
    };
    for (const char* line : kQualityBullets) {
        if (!built) break;
        built = card.message.paragraph(rich::rtPlain(line), &card.error);
    }
    if (built) {
        std::vector<std::vector<RichMessage::TableCell>> rows;
        rows.push_back({detail::cell("Bitrate", true),
                        detail::cell(std::to_string(
                                         q.effective.bitrate_bps / 1000) +
                                     "k")});
        rows.push_back({detail::cell("Frame size", true),
                        detail::cell(std::to_string(q.effective.frame_ms) +
                                     "ms")});
        rows.push_back({detail::cell("Complexity", true),
                        detail::cell(std::to_string(q.effective.complexity))});
        rows.push_back({detail::cell("DSP", true),
                        detail::cell(q.dsp_enabled ? "On" : "Off")});
        rows.push_back({detail::cell("VBR", true),
                        detail::cell(q.effective.vbr ? "On" : "Off")});
        rows.push_back({detail::cell("FEC", true),
                        detail::cell(q.effective.fec ? "On" : "Off")});
        rows.push_back({detail::cell("DTX", true),
                        detail::cell(q.effective.dtx ? "On" : "Off")});
        built = detail::addTable(card, "", std::move(rows), false);
    }
    if (built)
        built = card.message.paragraph(
            rich::rtPlain("Tap a value to cycle it. Changes apply "
                          "live."),
            &card.error);
    card.ok = built;
    return card;
}

// --- Lyrics ------------------------------------------------------------------
// Heading + collapsible details holding the lyric (one paragraph per
// blank-line-separated stanza; single newlines preserved).
inline RichCard lyricsCard(const std::string& title,
                           const std::string& lyrics,
                           const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(
        2, rich::rtPlain(title + " #lyrics"), &card.error);
    if (built) {
        std::vector<std::string> stanzas;
        std::string cur;
        std::size_t i = 0;
        while (i <= lyrics.size()) {
            std::size_t nl = lyrics.find('\n', i);
            std::string line = lyrics.substr(
                i, nl == std::string::npos ? std::string::npos : nl - i);
            if (line.empty()) {
                if (!cur.empty()) {
                    stanzas.push_back(cur);
                    cur.clear();
                }
            } else {
                if (!cur.empty()) cur += "\n";
                cur += line;
            }
            if (nl == std::string::npos) break;
            i = nl + 1;
        }
        if (!cur.empty()) stanzas.push_back(cur);
        if (stanzas.empty()) stanzas.push_back(lyrics);
        built = detail::addDetails(card, "Lyrics", stanzas, true);
    }
    card.ok = built;
    return card;
}

// --- Charts / stats ----------------------------------------------------------
// Generic ranked table (charts, /stats sections).
inline RichCard chartCard(
    const std::string& title,
    const std::vector<std::pair<std::string, std::string>>& rows,
    const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(2, rich::rtPlain(title), &card.error);
    if (built) {
        std::vector<std::vector<RichMessage::TableCell>> table;
        int i = 0;
        for (const auto& [name, value] : rows)
            table.push_back({detail::cell(std::to_string(++i)),
                             detail::cell(name), detail::cell(value)});
        if (!table.empty())
            built = detail::addTable(card, "", std::move(table));
    }
    card.ok = built;
    return card;
}

// --- Room card (step 4 surface; builder pinned now) -------------------------
inline RichCard roomCard(const std::string& room_name,
                         const std::vector<std::string>& members,
                         const std::string& now_playing,
                         const std::string& join_callback,
                         const std::string& leave_callback,
                         const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(2, rich::rtPlain(room_name),
                                      &card.error);
    if (built)
        built = card.message.buttonRow(
            {rich::RichButton::callback(rich::kBadgeRoom, "pl:noop",
                                        ButtonStyle::Primary)},
            "left", &card.error);
    if (built && !now_playing.empty())
        built = card.message.paragraph(
            rich::rtTexts({rich::rtBold(rich::rtPlain("Now playing: ")),
                           rich::rtPlain(now_playing)}),
            &card.error);
    if (built && !members.empty()) {
        std::vector<std::vector<RichMessage::TableCell>> rows;
        rows.push_back({detail::cell("Listening now", true)});
        for (const auto& m : members)
            rows.push_back({detail::cell(m)});
        built = detail::addTable(card, "", std::move(rows), false);
    }
    // Room controls: classic inline markup.
    std::vector<InlineButton> row;
    if (!join_callback.empty())
        row.push_back(InlineButton::callback(
            "Join room", join_callback, ButtonStyle::Success));
    if (!leave_callback.empty())
        row.push_back(InlineButton::callback(
            "Leave room", leave_callback, ButtonStyle::Danger));
    if (!row.empty()) card.keyboard.push_back(row);
    card.ok = built;
    return card;
}

// --- Recommendation (steps 5/6 surface; builder pinned now) -----------------
inline RichCard recommendationCard(const std::string& title,
                                   const std::string& artist,
                                   const std::string& reason,
                                   const std::string& thumb,
                                   const std::string& play_callback,
                                   const std::string& queue_callback,
                                   const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = true;
    if (!thumb.empty() && rich::isUsableInputFile(thumb))
        built = card.message.photoBlock(thumb, rich::rtPlain(""), Json(),
                                        false, &card.error);
    if (built)
        built = card.message.heading(
            2,
            rich::rtTexts({rich::rtBadge(rich::kBadgeMlPick),
                           rich::rtPlain(" " + title)}),
            &card.error);
    if (built && !artist.empty())
        built = card.message.paragraph(rich::rtPlain(artist), &card.error);
    if (built && !reason.empty())
        built = detail::addDetails(card, "Why this pick", {reason});
    std::vector<InlineButton> row;
    if (!play_callback.empty())
        row.push_back(InlineButton::callback(
            "Play", play_callback, ButtonStyle::Primary));
    if (!queue_callback.empty())
        row.push_back(InlineButton::callback(
            "Add to queue", queue_callback, ButtonStyle::Success));
    if (!row.empty()) card.keyboard.push_back(row);
    card.ok = built;
    return card;
}


// --- ML recommendations (step 6) -----------------------------------------
// Ranked table + styled button rows for the top picks. Callback data
// is pl:ml:<verb>:<token> (token minted by backend-go; 64-byte safe).
struct MlRecItem {
    int rank = 0;
    std::string title;
    std::string artist;
    std::string why;
    std::string token;
};

inline RichCard mlRecsCard(const std::string& heading,
                           const std::vector<MlRecItem>& items,
                           const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(
        2,
        rich::rtTexts({rich::rtBadge(rich::kBadgeMlPick),
                       rich::rtPlain(" " + heading)}),
        &card.error);
    if (built) {
        std::vector<std::vector<RichMessage::TableCell>> table;
        table.push_back({detail::cell("#", true),
                         detail::cell("Track", true),
                         detail::cell("Why", true)});
        for (const auto& it : items) {
            std::string track = it.title;
            if (!it.artist.empty()) track += " — " + it.artist;
            table.push_back({detail::cell(std::to_string(it.rank)),
                             detail::cell(track), detail::cell(it.why)});
        }
        built = detail::addTable(card, "", std::move(table));
    }
    int shown = 0;
    for (const auto& it : items) {
        if (it.token.empty() || shown >= 5) break;
        ++shown;
        std::string n = std::to_string(it.rank);
        card.keyboard.push_back({
            InlineButton::callback("Play " + n, "pl:ml:play:" + it.token,
                                   ButtonStyle::Primary),
            InlineButton::callback("+" + n, "pl:ml:plus:" + it.token,
                                   ButtonStyle::Success),
            InlineButton::callback("-" + n, "pl:ml:minus:" + it.token,
                                   ButtonStyle::Danger),
            InlineButton::callback("Why " + n, "pl:ml:why:" + it.token),
        });
    }
    card.ok = built;
    return card;
}

// Companion push (digest / heard / streak / journal): heading +
// paragraphs, classic fallback carries the same text.
inline RichCard companionCard(const std::string& heading,
                              const std::vector<std::string>& paragraphs,
                              const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(
        2,
        rich::rtTexts({rich::rtBadge(rich::kBadgeMlPick),
                       rich::rtPlain(" " + heading)}),
        &card.error);
    for (const auto& para : paragraphs) {
        if (!built || para.empty()) continue;
        built = card.message.paragraph(rich::rtPlain(para), &card.error);
    }
    card.ok = built;
    return card;
}

// --- Live-voice status (step 3 surface; builder pinned now) -----------------
// State badge only where one-two words do the job (LIVE when running);
// participants/model/voice stay plain table rows.
inline RichCard liveVoiceStatusCard(
    bool running, const std::vector<std::string>& participants,
    const std::string& model, const std::string& voice,
    const std::string& classic_html,
    const std::vector<std::pair<std::string, std::string>>& extra_rows = {}) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(
        2,
        running ? rich::rtTexts({rich::rtPlain("Live Voice "),
                                 rich::rtBadge(rich::kBadgeLive)})
                : rich::rtPlain("Live Voice"),
        &card.error);
    if (built) {
        std::vector<std::vector<RichMessage::TableCell>> rows;
        rows.push_back({detail::cell("State", true),
                        detail::cell(running ? "running" : "idle")});
        std::string who;
        for (const auto& p : participants) {
            if (!who.empty()) who += ", ";
            who += p;
        }
        rows.push_back({detail::cell("In call", true),
                        detail::cell(who.empty() ? "—" : who)});
        if (!model.empty())
            rows.push_back({detail::cell("Model", true),
                            detail::cell(model)});
        if (!voice.empty())
            rows.push_back({detail::cell("Voice", true),
                            detail::cell(voice)});
        for (const auto& [k, v] : extra_rows)
            if (!v.empty())
                rows.push_back({detail::cell(k, true), detail::cell(v)});
        built = detail::addTable(card, "", std::move(rows), false);
    }
    card.ok = built;
    return card;
}

// --- HTML + declared media (addMedia) -------------------------------------
// Rich HTML source with one declared photo, referenced as
// tg://photo?id=cover. FLAG: that reference convention is the
// documented server-side one but unverified from this tree (see
// rich_message.hpp header); the classic fallback carries the same
// text + keyboard, so a wrong convention degrades to a text card,
// never a lost message. Bot sender only (Html source).
inline RichCard htmlPhotoCard(const std::string& html,
                              const std::string& photo,
                              InlineKeyboard kb,
                              const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    // Classic inline markup buttons (user order 2026-12-12):
    // nested rich buttons only for ordered badges/profile.
    card.keyboard = kb;
    card.message = rich::RichMessage::fromHtml(
        "<img src=\"tg://photo?id=cover\">\n" + html);
    std::string err;
    Json content = rich::mediaPhotoContent(photo, false, &err);
    card.ok = !content.isNull() &&
              card.message.addMedia("cover", content, &err);
    card.error = err;
    return card;
}

// --- Compass recommendations (step 5 surface) ------------------------------
// One card for the whole pick list (Parlay bot._send_items): ranked
// table with ML PICK badge + reason details, and one styled
// - i / + i keyboard row per item (Danger/Success). The keyboard
// (not in-block button rows) carries the feedback so the classic
// fallback keeps working +/- buttons; callback data is the
// broker-minted owner-bound token, never the track id.
struct CompassItem {
    std::string title;       // raw
    std::string artist;      // raw, may be empty
    std::string duration;    // "3:34", may be empty
    std::string reason;      // raw
    std::string source_url;  // may be empty
    std::string plus_callback;
    std::string minus_callback;
};
inline RichCard compassCard(const std::string& title,
                            const std::vector<CompassItem>& items,
                            const std::string& classic_html) {
    // Redesign (user order 2026-12-13): no big ML PICK pill, no
    // huge bottom -/+ markup rows. Small ML PICK chip nested in
    // the heading line; per song: name + duration, directly below
    // an L-connector bullet line with two small nested buttons
    // + (green) and - (red). Same pattern every pick.
    RichCard card;
    card.classic_html = classic_html;
    card.keyboard = {};
    Json ml_chip = rich::rtButton(
        rich::RichButton::callback(rich::kBadgeMlPick, "pl:noop",
                                   ButtonStyle::Primary),
        &card.error);
    bool built = !ml_chip.isNull();
    if (built)
        built = card.message.heading(
            2,
            rich::rtTexts({rich::rtPlain(title + " "),
                           std::move(ml_chip)}),
            &card.error);
    if (built && items.empty())
        built = card.message.paragraph(
            rich::rtItalic(rich::rtPlain("No suggestions right now.")),
            &card.error);
    int n = 0;
    for (const auto& item : items) {
        if (!built) break;
        ++n;
        Json title_rt = rich::rtPlain(detail::raw(
            ui_texts::htmlEscape(rich::htmlUnescape(item.title))));
        if (!item.source_url.empty())
            title_rt = rich::rtUrl(title_rt, item.source_url);
        std::vector<Json> parts = {
            rich::rtPlain(std::to_string(n) + ". "),
            rich::rtBold(title_rt)};
        if (!item.duration.empty())
            parts.push_back(
                rich::rtPlain(" : " + item.duration));
        if (!item.artist.empty())
            parts.push_back(rich::rtItalic(rich::rtPlain(
                " — " + detail::raw(ui_texts::htmlEscape(
                            rich::htmlUnescape(item.artist))))));
        built = card.message.paragraph(rich::rtTexts(parts),
                                       &card.error);
        if (!built) break;
        // Connected bullet line directly below the song with the
        // two small fixed nested buttons.
        std::vector<Json> fb = {
            rich::rtPlain("   \u2570\u2500 \u2022 ")};
        if (!item.plus_callback.empty()) {
            Json plus = rich::rtButton(
                rich::RichButton::callback("+", item.plus_callback,
                                           ButtonStyle::Success),
                &card.error);
            if (plus.isNull()) { built = false; break; }
            fb.push_back(std::move(plus));
            fb.push_back(rich::rtPlain(" "));
        }
        if (!item.minus_callback.empty()) {
            Json minus = rich::rtButton(
                rich::RichButton::callback("-", item.minus_callback,
                                           ButtonStyle::Danger),
                &card.error);
            if (minus.isNull()) { built = false; break; }
            fb.push_back(std::move(minus));
        }
        if (fb.size() > 1)
            built = card.message.paragraph(rich::rtTexts(fb),
                                           &card.error);
    }
    if (built)
        built = card.message.footer(
            rich::rtItalic(rich::rtPlain(
                "Tap + or - under a pick to teach Compass.")),
            &card.error);
    card.ok = built;
    return card;
}

// --- Membership audit notice (step 5) --------------------------------------
// Owner-only rich card (Parlay MembershipNotifier): never sent into
// the chat that triggered the event. adder_id 0 = could not be
// determined, said plainly (AC-MEM-002.2).
inline RichCard membershipCard(const std::string& action,
                               const std::string& chat_title,
                               int64_t chat_id,
                               const std::string& adder_name,
                               int64_t adder_id,
                               const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool added = action == "added";
    bool built = card.message.heading(
        2, rich::rtPlain(added ? "Account added to a chat"
                               : "Account removed from a chat"),
        &card.error);
    if (built) {
        std::string chat = chat_title.empty()
                               ? "chat " + std::to_string(chat_id)
                               : chat_title + " (" +
                                     std::to_string(chat_id) + ")";
        std::string line;
        if (added && adder_id != 0) {
            std::string who = adder_name.empty()
                                  ? "user " + std::to_string(adder_id)
                                  : adder_name + " (" +
                                        std::to_string(adder_id) + ")";
            line = "Your account was added to " + chat + " by " + who + ".";
        } else if (added) {
            line = "Your account was added to " + chat +
                   ", but the adder could not be determined.";
        } else {
            line = "Your account left or was removed from " + chat + ".";
        }
        built = card.message.paragraph(rich::rtPlain(line), &card.error);
    }
    card.ok = built;
    return card;
}

// --- VC activity (step 5) ---------------------------------------------------
// Parlay activity status_text as the lead line plus the stored
// facts as a table; badge only for the one-word LIVE state.
inline RichCard activityCard(
    bool call_active, const std::string& status_text,
    const std::vector<std::pair<std::string, std::string>>& rows,
    const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(
        2,
        call_active ? rich::rtTexts({rich::rtPlain("Voice Chat "),
                                     rich::rtBadge(rich::kBadgeLive)})
                    : rich::rtPlain("Voice Chat"),
        &card.error);
    if (built && !status_text.empty())
        built = card.message.paragraph(rich::rtPlain(status_text),
                                       &card.error);
    if (built && !rows.empty()) {
        std::vector<std::vector<RichMessage::TableCell>> table;
        for (const auto& [k, v] : rows)
            table.push_back({detail::cell(k, true), detail::cell(v)});
        built = detail::addTable(card, "", std::move(table), false);
    }
    card.ok = built;
    return card;
}

// --- Errors -------------------------------------------------------------------
// Plain reason + collapsible detail; never raw provider JSON.
inline RichCard errorCard(const std::string& title,
                          const std::string& reason,
                          const std::string& detail_text,
                          const std::string& classic_html) {
    RichCard card;
    card.classic_html = classic_html;
    bool built = card.message.heading(2, rich::rtPlain(title), &card.error);
    if (built && !reason.empty())
        built = card.message.paragraph(rich::rtPlain(reason), &card.error);
    if (built && !detail_text.empty())
        built = detail::addDetails(card, "Details", {detail_text});
    card.ok = built;
    return card;
}

}  // namespace parlay::rich_ui
