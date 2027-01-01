# Changelog

Notable changes in BDrive. Releases with nothing notable are left out.

## Unreleased

### Added

- `teldrive upgrade --rollback` swaps back to the binary the last upgrade replaced. ([bdrive#a733cec](https://github.com/BenjiThatFoxGuy/bdrive/commit/a733cec))

### Changed

- A tagged release is also published as the `nightly` image. ([bdrive#820cdc5](https://github.com/BenjiThatFoxGuy/bdrive/commit/820cdc5))
- `teldrive upgrade` no longer runs a downloaded script: it verifies the release checksum and keeps one previous binary. ([bdrive#a733cec](https://github.com/BenjiThatFoxGuy/bdrive/commit/a733cec), [bdrive#517cdd0](https://github.com/BenjiThatFoxGuy/bdrive/commit/517cdd0))

### Fixed

- The info tab shows the full server version and links to it. ([bdrive-ui#1842508](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/1842508))

### Upgrade notes

- `teldrive upgrade` is disabled in the Docker image. Pull a newer image or use Watchtower.

## [1.14.1](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.14.1) - 2027-01-01

### Fixed

- PDF previews work again: PDF.js now ships inside the web UI instead of loading from an outside service. ([bdrive-ui#b77ec9d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/b77ec9d), fixes [#86](https://github.com/BenjiThatFoxGuy/bdrive/issues/86))

## [1.14.0](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.14.0) - 2026-12-31

### Added

- Upload by sending files to a bot: pick a folder, or set a default with `/start`. ([bdrive#8360082](https://github.com/BenjiThatFoxGuy/bdrive/commit/8360082), [bdrive#9386e7e](https://github.com/BenjiThatFoxGuy/bdrive/commit/9386e7e), [bdrive-ui#4353262](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/4353262))
- Folder thumbnails, chosen or picked up from files named `cover`, `folder`, `poster` and so on. ([bdrive#8d6f954](https://github.com/BenjiThatFoxGuy/bdrive/commit/8d6f954), [bdrive-ui#f1e113d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/f1e113d))

## [1.13.0](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.13.0) - 2026-12-31

### Added

- The server finishes your uploads: parts are staged on disk and sent to Telegram even if the client disconnects. ([bdrive#a7ad9e0](https://github.com/BenjiThatFoxGuy/bdrive/commit/a7ad9e0))
- Upload recovery dashboard, with repair of broken files from verified copies. ([bdrive#c4cf9fe](https://github.com/BenjiThatFoxGuy/bdrive/commit/c4cf9fe), [bdrive#ace57e0](https://github.com/BenjiThatFoxGuy/bdrive/commit/ace57e0), [bdrive-ui#3d4886d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3d4886d), [bdrive-ui#91e038a](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/91e038a))
- Live activity monitor: upload progress, flood waits, stalls and history. ([bdrive#726a01b](https://github.com/BenjiThatFoxGuy/bdrive/commit/726a01b), [bdrive-ui#cf2cf98](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/cf2cf98))
- Optional local file cache in memory and on disk, with preload. ([bdrive#fa7cd0e](https://github.com/BenjiThatFoxGuy/bdrive/commit/fa7cd0e), [bdrive#637ad90](https://github.com/BenjiThatFoxGuy/bdrive/commit/637ad90), [bdrive-ui#c247965](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/c247965), [bdrive-ui#c437b2d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/c437b2d))
- API keys, usable in place of a session token. ([bdrive#93f6048](https://github.com/BenjiThatFoxGuy/bdrive/commit/93f6048), [bdrive-ui#d6be86a](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/d6be86a))
- Choose whether bots or your user account do the work. ([bdrive#3c36019](https://github.com/BenjiThatFoxGuy/bdrive/commit/3c36019), [bdrive-ui#fc12a33](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/fc12a33))
- Encrypt or decrypt existing files, including in bulk. ([bdrive#dfb2749](https://github.com/BenjiThatFoxGuy/bdrive/commit/dfb2749), [bdrive-ui#fd32818](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/fd32818))
- Open files and folders in new browser tabs. ([bdrive-ui#b924ff2](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/b924ff2))
- `.DS_Store`, `._*` and `desktop.ini` files are kept in the database instead of Telegram. ([bdrive#d530704](https://github.com/BenjiThatFoxGuy/bdrive/commit/d530704))

### Changed

- Telegram connections are kept open and shared, instead of connecting for each request. ([bdrive#fc7b4a5](https://github.com/BenjiThatFoxGuy/bdrive/commit/fc7b4a5))

### Fixed

- Incomplete uploads could be saved as unreadable files. ([bdrive#e91ac61](https://github.com/BenjiThatFoxGuy/bdrive/commit/e91ac61))
- Failed upload parts were counted as done. ([bdrive-ui#d1b9edb](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/d1b9edb))
- Tapping, long-press and menus work on Android and iOS. ([bdrive-ui#663d3ea](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/663d3ea), [bdrive-ui#549eddf](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/549eddf))

### Upgrade notes

- Uploads are staged under `files.cache.disk-path` until they reach Telegram. Give it persistent storage, even with the cache off.

## [1.12.7](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.12.7) - 2026-11-21

### Added

- Bot token cleanup: remove dead tokens with one button. ([bdrive#8fb8e1f](https://github.com/BenjiThatFoxGuy/bdrive/commit/8fb8e1f), [bdrive-ui#3a30732](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3a30732))

### Fixed

- An unreachable time server could crash requests. ([bdrive#4e51f10](https://github.com/BenjiThatFoxGuy/bdrive/commit/4e51f10))

## [1.12.6](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.12.6) - 2026-11-21

### Added

- File-level deduplication, with a `teldrive deduplicate` command for files you already have. ([bdrive#14d591c](https://github.com/BenjiThatFoxGuy/bdrive/commit/14d591ca148d1e18e20de7e00601e0c8697d88e2), [bdrive#2f216a1](https://github.com/BenjiThatFoxGuy/bdrive/commit/2f216a163157582cb00117d80871e771900fcea9), [bdrive#bce6470](https://github.com/BenjiThatFoxGuy/bdrive/commit/bce6470dcad4b4bd780ea76e191e7ec0359c4d11))
- Short share links, optionally on a separate domain. ([bdrive#2c58f51](https://github.com/BenjiThatFoxGuy/bdrive/commit/2c58f51), [bdrive-ui#abab7e4](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/abab7e4))
- Video and PSD thumbnails through ffmpeg. Requires an imgproxy instance. ([bdrive#05e2aa5](https://github.com/BenjiThatFoxGuy/bdrive/commit/05e2aa5))
- Photoshop preview with layer toggling. ([bdrive-ui#4496b1f](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/4496b1f207d1378b0bd753b7c957d36b560f16e4), [bdrive#0952477](https://github.com/BenjiThatFoxGuy/bdrive/commit/0952477deb9edcbafa273aa9b61ae831d7b758e7))
- Apple Wallet pass preview. ([bdrive-ui#c89eef9](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/c89eef9d7429b48863dc80b0bbbafaebfcb99fe7), [bdrive#39ba082](https://github.com/BenjiThatFoxGuy/bdrive/commit/39ba082d187ac54427d40098a48262f251d79f14))
- 3D model viewer. ([bdrive#4f60c00](https://github.com/BenjiThatFoxGuy/bdrive/commit/4f60c00), [bdrive-ui#21893aa](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/21893aa))
- Comic book (CBZ) reader with ComicInfo.xml details. ([bdrive#043e371](https://github.com/BenjiThatFoxGuy/bdrive/commit/043e371), [bdrive-ui#9208406](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/9208406))
- Browse inside zip and Unity packages. ([bdrive#dee0ac9](https://github.com/BenjiThatFoxGuy/bdrive/commit/dee0ac9), [bdrive#7d2272b](https://github.com/BenjiThatFoxGuy/bdrive/commit/7d2272b), [bdrive-ui#3d58d0e](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3d58d0e), [bdrive-ui#ddeaefc](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/ddeaefc))

### Fixed

- Broken files and database outages at startup no longer restart the server. ([bdrive#e4d136c](https://github.com/BenjiThatFoxGuy/bdrive/commit/e4d136c))

## [1.12.5](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.12.5) - 2026-07-18

### Added

- Download whole folders as a zip. ([bdrive#987b9ba](https://github.com/BenjiThatFoxGuy/bdrive/commit/987b9ba))

## [1.12.0](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.12.0) - 2026-07-18

### Added

- Starred files, with their own view and search filter. ([bdrive#65fe117](https://github.com/BenjiThatFoxGuy/bdrive/commit/65fe117), [bdrive-ui#61b9fce](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/61b9fce))
- Download files and shares as a zip. ([bdrive#54ccb53](https://github.com/BenjiThatFoxGuy/bdrive/commit/54ccb53), [bdrive-ui#599cd66](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/599cd66))

### Changed

- Uploading a name that already exists asks whether to skip, cancel, overwrite or rename. ([bdrive-ui#3cb72ad](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3cb72ad92c0afa80dc80c173dd5900901116f478))

### Fixed

- Share links ignored sorting. ([bdrive-ui#6851bf4](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/6851bf4))

## [1.11.6](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.11.6) - 2026-06-25

### Fixed

- Videos keep their own aspect ratio instead of being forced to 16:9. ([bdrive-ui#e2b31f1](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/e2b31f18fb295d8dd69cbc360ba996753d1655f7))

## [1.11.5](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.11.5) - 2026-06-25

### Added

- "Show in Folder" from search and recent files. ([bdrive#fab018d](https://github.com/BenjiThatFoxGuy/bdrive/commit/fab018d279302b69c577fa8900cee960febb45e3), [bdrive-ui#919b941](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/919b9415923daed23d42db05e63109926b4712e0), [bdrive-ui#7c20baa](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/7c20baaa3e127bf35cbbe25ec446e369b29036db))

## [1.11.1](https://github.com/BenjiThatFoxGuy/bdrive/releases/tag/1.11.1) - 2026-06-24

### Changed

- First BDrive release, forked from Teldrive 1.8.3 and renamed.
