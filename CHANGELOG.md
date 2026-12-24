# Changelog

## 0.2.0

- Moved to GitHub. Releases are built and signed by Silo's shared plugin
  release workflow and publish `checksums.txt` and a Sigstore bundle.
- The README documents what the plugin sends to Watchlo and where to get
  support.

## 0.1.5

- A finished playback now adds the play to Watchlo's history, then clears the
  resume point. Before, finished episodes were never marked watched in Watchlo,
  because Silo treats a completed stop as the provider recording the watch and
  skips its own watched export. If the play cannot be saved, the resume point
  is kept and Silo retries.
- Every play sent to Watchlo is tagged with the watch service `silo`.
- The plugin always uses https://watchlo.tv. The server setting is removed.

## 0.1.0

- First release: two-way watch history, watchlist and ratings, resume progress
  import, and live playback progress.
