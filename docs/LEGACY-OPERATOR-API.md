# Local operator API

The current Telegram Mini App uses the signed room gateway; it never needs an
operator token. Keep the backend bound to loopback and block `/api/v1/` at
public proxies. A loopback health request to `/api/v1/healthz` still works
without credentials.

Legacy state, queue, playback controls and cached FLAC streaming are disabled
unless you set a separate, random `PARLAY_LEGACY_API_TOKEN` in the backend's
private service environment and restart it. Only local operator requests with
`Authorization: Bearer <operator-token>` are accepted. Do not reuse the bot,
room session or core token. Do not put this value in a browser or inject it
into requests forwarded by a public proxy.

State and control responses contain display metadata and player settings, never
provider transport URLs, signed artwork, local file paths or raw provider errors.
