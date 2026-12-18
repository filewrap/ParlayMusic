# YouTube playback and metadata

A personal-room YouTube item is a link to the visible, official YouTube player. That player runs on the listener’s device. It is not a source of audio or video to relay into Telegram voice chats. For voice or a downloadable file, choose a separate source you are authorized to distribute (for example, your own uploaded recording). Parlay does not substitute another upload for a denied YouTube request.

Paste a single YouTube link or eleven-character video ID to create a player link without contacting YouTube on the backend. The local link is not a claim that the video is public, playable, or embeddable: YouTube decides that in the player. If embeds are disabled, open the canonical watch page.

Text search optionally uses the official YouTube Data API v3 search endpoint. Configure an operator-owned, restricted key as the private backend environment variable `PARLAY_YOUTUBE_DATA_API_KEY`. Do not pass this into the Mini App. No key is required for direct links. Do not add or export account cookies; no cookie mount, extraction daemon or token sidecar is used for YouTube. Do not replace a blocked URL with a proxy.

Authentication errors, access refusals and quota exhaustion are final for that request. Search distinguishes quota and rate-limit errors; it does not switch identities, use another key or fall back to an unofficial endpoint. A temporary server failure without an upstream retry delay gets at most one short, cancellable retry. No upstream body, query-string credential or token is included in the error shown to users.

References: [YouTube Terms](https://www.youtube.com/static?template=terms), [Developer Policies](https://developers.google.com/youtube/terms/developer-policies), [IFrame Player events](https://developers.google.com/youtube/iframe_api_reference#onError), [Data API errors](https://developers.google.com/youtube/data/reference/rest/v3/errors).

## ML audio is separate

The ML worker never fetches a YouTube track, a third-party proxy copy or a public preview for training. Optional hearing uses separately authorized PCM WAV files. Set the private absolute directory `PARLAY_ML_AUTHORIZED_AUDIO_DIR` and put a read-only `manifest.json` there:

```json
[{"id":"local:demo","title":"My recording","artist":"Studio","file":"demo.wav","authorized_for_ml":true}]
```

Only include recordings for which you have ML-use permission. WAV input must be 16-bit PCM, mono/stereo, 8–96 kHz; up to 90 seconds are copied for analysis. Work copies do not overwrite the originals. The ID is catalog identity, not a URL. CLI and scheduled discovery no longer scrape YouTube or ingest chart rows for training. Existing datasets aren't erased or certified by this change; check their provenance separately before training.
