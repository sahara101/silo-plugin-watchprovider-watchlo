# Silo watch provider for Watchlo

A [Silo](https://siloserver.org) plugin (`watch_sync_provider.v1`) that syncs a Silo profile with a [Watchlo](https://watchlo.tv) account through Watchlo's v1 API.

## What syncs

| Feature | Silo → Watchlo | Watchlo → Silo |
| --- | --- | --- |
| Watch history (movies, episodes) | `POST /api/v1/history`, `POST /api/v1/history/remove` | `GET /api/v1/history` |
| Watchlist (movies, series) | `POST` / `DELETE /api/v1/lists/watchlist/items` | `GET /api/v1/lists/watchlist/items` |
| Ratings (movies, series; episodes export only) | `POST /api/v1/ratings`, `POST /api/v1/ratings/remove` | `GET /api/v1/ratings` |
| Resume progress | `PUT /api/v1/playback` while playing | `GET /api/v1/playback` |
| Finished playback | The play is added to history, then the resume point is cleared | |

Titles are matched by TMDB ID, with IMDb as a fallback. Episodes go by their series' IDs plus season and episode number. Watchlo has no TVDB IDs, so a title Silo knows only by TVDB is skipped.

Every play the plugin adds is tagged with Watchlo's watch service `silo`, whichever app played it.

Every write is safe to replay: Watchlo deduplicates a play by title and exact play time, and reports unchanged ratings and watchlist items that already exist.

## Setup

1. Download the binary for the Silo server's platform from the [latest release](https://github.com/sahara101/silo-plugin-watchprovider-watchlo/releases/latest) (`plugin-linux-amd64` for a usual Docker install). Releases are built and signed by Silo's shared plugin release workflow; `checksums.txt` lists each binary's SHA-256.
2. In Silo: **Admin → Integrations → Plugins → Catalog → Install from a file**, and upload the binary.
3. In Watchlo: **Settings → Account → API tokens**, create a token.
4. In Silo, connect Watchlo from the profile's watch-provider settings and paste the token.

## Network access and data

The plugin connects only to `https://watchlo.tv`, over HTTPS, with the connection's Watchlo API token as a bearer token. It sends:

- the TMDB or IMDb IDs of titles (series IDs plus season and episode numbers for episodes), and play times;
- playback position and duration while you watch;
- watchlist changes and ratings.

It reads the account's history, resume points, watchlist and ratings. Silo stores the token; the plugin keeps no data of its own.

## Support

Report bugs and questions in [GitHub issues](https://github.com/sahara101/silo-plugin-watchprovider-watchlo/issues). For security problems, see [SECURITY.md](SECURITY.md).

## Development

```sh
make test
make build-all
./dist/plugin-darwin-arm64 manifest   # print the manifest
```

Built on [silo-plugin-sdk](https://github.com/Silo-Server/silo-plugin-sdk), following the structure of Silo's MDBList and Simkl watch providers. Licensed AGPL-3.0-only.
