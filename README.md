> ⚠️ **Unofficial Fork Disclaimer**
> This is an **unofficial fork** of [Teldrive](https://github.com/tgdrive/teldrive), rebranded as BDrive.
> I am **not affiliated with the upstream maintainers**, and this fork **does not intend to be malicious or harmful** in any way.
> Please **read the source code** if you're unsure or want to verify that it behaves as described.
> Contributions, feedback, and scrutiny are welcome.

---

# BDrive
[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/benjithatfoxguy/bdrive)

BDrive is a powerful utility that enables you to organise your telegram files and much more.

## Advantages Over Alternative Solutions

- **Exceptional Speed:** BDrive stands out among similar tools, thanks to its implementation in Go, a language known for its efficiency. Its performance surpasses alternatives written in Python and other languages, with the exception of Rust.

- **Enhanced Management Capabilities:** BDrive not only excels in speed but also offers an intuitive user interface for efficient file interaction which other tool lacks. Its compatibility with Rclone further enhances file management.

> [!IMPORTANT]
> BDrive functions as a wrapper over your Telegram account, simplifying file access. However, users must adhere to the limitations imposed by the Telegram API. BDrive is not responsible for any consequences arising from non-compliance with these API limits. You will be banned instantly if you misuse telegram API.

Visit https://bdrive-docs.pages.dev for setting up BDrive.

## Improvements Over Upstream Teldrive

This section tracks functional changes made in this fork relative to [tgdrive/teldrive](https://github.com/tgdrive/teldrive) 1.8.3, the version BDrive is forked from. Upstream has since been rewritten as 2.x, which has its own take on some of these (such as PDF.js previews, comic reading and API keys). This is distinct from the "Advantages Over Alternative Solutions" section above, which compares BDrive to unrelated third-party tools.

### Uploads and data safety

- **Added: file-level deduplication.** Uploading a file identical (by BLAKE3 content hash) to one you already have no longer stores a second copy in Telegram. The new file is linked to the existing one and only gets its own storage once either copy is modified. The web UI has a Deduplication settings tab and a per-file duplicates view, and a `teldrive deduplicate` command links the duplicates you already have. Per-user and non-encrypted files only. See [docs/cli/deduplicate.md](https://bdrive-docs.pages.dev/docs/cli/deduplicate) for details. ([bdrive#14d591c](https://github.com/BenjiThatFoxGuy/bdrive/commit/14d591ca148d1e18e20de7e00601e0c8697d88e2), [bdrive#2f216a1](https://github.com/BenjiThatFoxGuy/bdrive/commit/2f216a163157582cb00117d80871e771900fcea9), [bdrive#bce6470](https://github.com/BenjiThatFoxGuy/bdrive/commit/bce6470dcad4b4bd780ea76e191e7ec0359c4d11))

- **Added: the server finishes your uploads.** Uploaded parts are staged on the server's disk, and the server then sends them to Telegram itself, even if the client disconnects. Retries join the running job instead of starting over. ([bdrive#a7ad9e0](https://github.com/BenjiThatFoxGuy/bdrive/commit/a7ad9e0))

- **Added: upload recovery and repair.** A dashboard shows stuck uploads and why they are held, and lets you download, retry or discard them. It can also scan your existing files and repair broken ones from verified copies. ([bdrive#c4cf9fe](https://github.com/BenjiThatFoxGuy/bdrive/commit/c4cf9fe), [bdrive#ace57e0](https://github.com/BenjiThatFoxGuy/bdrive/commit/ace57e0), [bdrive-ui#3d4886d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3d4886d), [bdrive-ui#91e038a](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/91e038a))

- **Added: upload by sending files to a bot.** Forward or send a file to one of your bots, pick a folder, and it appears in your drive without being uploaded again. `/start` sets a default folder so files save with no questions. ([bdrive#8360082](https://github.com/BenjiThatFoxGuy/bdrive/commit/8360082), [bdrive#9386e7e](https://github.com/BenjiThatFoxGuy/bdrive/commit/9386e7e), [bdrive-ui#4353262](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/4353262))

- **Changed: uploading a file whose name already exists now prompts instead of failing.** Upstream aborted the upload with a duplicate-name error. BDrive asks per file whether to **Skip**, **Cancel**, **Overwrite** or **Rename**. ([bdrive-ui#3cb72ad](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3cb72ad92c0afa80dc80c173dd5900901116f478))

- **Added: OS metadata files stay out of Telegram.** `.DS_Store`, `._*` and `desktop.ini` files are stored in the database instead of taking up Telegram messages, and still appear to rclone mounts. ([bdrive#d530704](https://github.com/BenjiThatFoxGuy/bdrive/commit/d530704))

### Browsing, downloading and sharing

- **Added: "Download as Zip" as a multi-download alternative.** Download multiple files or whole folders as a single zip, from your own drive or from a share. The server streams it, so the archive is never buffered in memory. This also avoids Firefox and Safari blocking batches of separate downloads. ([bdrive#54ccb53](https://github.com/BenjiThatFoxGuy/bdrive/commit/54ccb53c8b382d44b910164071b0a95540df4e34), [bdrive-ui#599cd66](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/599cd66e15b39c24c471e5f02d3e2e3809828828))

- **Added: short share links.** Shares can have short custom codes, each with its own direct-link and zip policy, optionally served from a separate short domain. ([bdrive#2c58f51](https://github.com/BenjiThatFoxGuy/bdrive/commit/2c58f51), [bdrive-ui#abab7e4](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/abab7e4))

- **Added: "Show in Folder".** From search or recent results, jump to the file's actual folder with the file selected. ([bdrive#fab018d](https://github.com/BenjiThatFoxGuy/bdrive/commit/fab018d279302b69c577fa8900cee960febb45e3), [bdrive-ui#919b941](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/919b9415923daed23d42db05e63109926b4712e0), [bdrive-ui#7c20baa](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/7c20baaa3e127bf35cbbe25ec446e369b29036db))

- **Added: folder thumbnails.** Give a folder a cover image by choosing one, or by naming it `cover`, `folder`, `poster` and so on. Chosen images are also written into the folder, so rclone mounts and media servers see them. ([bdrive#8d6f954](https://github.com/BenjiThatFoxGuy/bdrive/commit/8d6f954), [bdrive-ui#f1e113d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/f1e113d))

- **Added: starred files and open in new tab.** Star files to find them in their own view or filter search by them, and open files or folders in new browser tabs. ([bdrive#65fe117](https://github.com/BenjiThatFoxGuy/bdrive/commit/65fe117), [bdrive-ui#61b9fce](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/61b9fce), [bdrive-ui#b924ff2](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/b924ff2))

- **Added: encrypt or decrypt existing files.** Right-click files to encrypt or decrypt them in place, including in bulk. ([bdrive#dfb2749](https://github.com/BenjiThatFoxGuy/bdrive/commit/dfb2749), [bdrive-ui#fd32818](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/fd32818))

### Previews and thumbnails

- **Added: ffmpeg-based video thumbnails.** Videos show a thumbnail in the file browser, including encrypted ones. PSD files get thumbnails too. Thumbnails require an imgproxy instance. ([bdrive#05e2aa5](https://github.com/BenjiThatFoxGuy/bdrive/commit/05e2aa5))

- **Added: Photoshop (`.psd`) preview with layer toggling in the web UI.** See a Photoshop file in the browser and show or hide its layers and groups. It is an approximation: layer effects, vector masks and adjustment layers aren't rendered. `.psb` is not supported. ([bdrive-ui#4496b1f](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/4496b1f207d1378b0bd753b7c957d36b560f16e4), [bdrive#0952477](https://github.com/BenjiThatFoxGuy/bdrive/commit/0952477deb9edcbafa273aa9b61ae831d7b758e7))

- **Added: Apple Wallet passes (`.pkpass`) preview in the web UI.** Passes render the way Wallet shows them, with scannable barcodes and back fields, and downloaded passes open in Wallet on iOS and macOS. Signatures are not verified. ([bdrive-ui#c89eef9](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/c89eef9d7429b48863dc80b0bbbafaebfcb99fe7), [bdrive#39ba082](https://github.com/BenjiThatFoxGuy/bdrive/commit/39ba082d187ac54427d40098a48262f251d79f14))

- **Added: 3D model viewer.** Preview `fbx`, `gltf`, `glb`, `obj`, `stl`, `ply` and `dae` models in an interactive three.js viewer. ([bdrive#4f60c00](https://github.com/BenjiThatFoxGuy/bdrive/commit/4f60c00), [bdrive-ui#21893aa](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/21893aa))

- **Added: CBZ (Comic Book Archive) browsing with ComicInfo.xml metadata support.** Read comics in the browser, with a panel showing their ComicInfo.xml metadata. ([bdrive#043e371](https://github.com/BenjiThatFoxGuy/bdrive/commit/043e371), [bdrive-ui#9208406](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/9208406))

- **Added: browse inside zip and Unity packages.** Open `.zip` and `.unitypackage` files as folders and extract single files from them. ([bdrive#dee0ac9](https://github.com/BenjiThatFoxGuy/bdrive/commit/dee0ac9), [bdrive#7d2272b](https://github.com/BenjiThatFoxGuy/bdrive/commit/7d2272b), [bdrive-ui#3d58d0e](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3d58d0e), [bdrive-ui#ddeaefc](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/ddeaefc))

### Server, performance and control

- **Added: live activity monitor.** A panel shows what the server is doing: per-part upload progress, Telegram flood waits, stalls, history and open connections. ([bdrive#726a01b](https://github.com/BenjiThatFoxGuy/bdrive/commit/726a01b), [bdrive-ui#cf2cf98](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/cf2cf98))

- **Added: local file cache.** An optional memory and disk cache serves repeat requests without going to Telegram. Preload files or folders into it, and clear it from settings. ([bdrive#fa7cd0e](https://github.com/BenjiThatFoxGuy/bdrive/commit/fa7cd0e), [bdrive#637ad90](https://github.com/BenjiThatFoxGuy/bdrive/commit/637ad90), [bdrive-ui#c247965](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/c247965), [bdrive-ui#c437b2d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/c437b2d))

- **Changed: Telegram connections are kept open.** One shared pool of signed-in clients serves uploads, streams and thumbnails, instead of connecting for each request. ([bdrive#fc7b4a5](https://github.com/BenjiThatFoxGuy/bdrive/commit/fc7b4a5))

- **Added: choose which account does the work.** Use bots first, prefer your user account with bots as fallback, or use the user account only. ([bdrive#3c36019](https://github.com/BenjiThatFoxGuy/bdrive/commit/3c36019), [bdrive-ui#fc12a33](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/fc12a33))

- **Added: bot token cleanup.** One button finds and removes dead bot tokens, and keeps the ones that only failed temporarily. ([bdrive#8fb8e1f](https://github.com/BenjiThatFoxGuy/bdrive/commit/8fb8e1f), [bdrive-ui#3a30732](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/3a30732))

- **Added: API keys.** Create keys for scripts and clients in your account settings, with last-used details for each. ([bdrive#93f6048](https://github.com/BenjiThatFoxGuy/bdrive/commit/93f6048), [bdrive-ui#d6be86a](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/d6be86a))

### Fixes to Teldrive's own bugs

- **Fixed: PDF previews.** PDFs were loaded through a third-party host, `pdfview.pages.dev`, which stopped resolving. PDF.js now ships inside the web UI. ([bdrive-ui#b77ec9d](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/b77ec9d))

- **Fixed: incomplete uploads could be saved as files.** A file could be created from a partial upload, leaving it unreadable. The server now checks that every part is there first. ([bdrive#e91ac61](https://github.com/BenjiThatFoxGuy/bdrive/commit/e91ac61))

- **Fixed: upload sessions weren't limited to their owner.** Looking up or deleting an upload session is now restricted to the user who created it. ([bdrive#0c02702](https://github.com/BenjiThatFoxGuy/bdrive/commit/0c02702))

- **Fixed: password-protected and expired shares.** Images and videos in password-protected shares now load, and an expired share no longer stays open from cache. ([bdrive#11a38c0](https://github.com/BenjiThatFoxGuy/bdrive/commit/11a38c0), [bdrive-ui#2ee3fb7](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/2ee3fb7))

- **Fixed: failed upload parts counted as done.** The web UI now retries a failed part instead of treating it as uploaded. ([bdrive-ui#d1b9edb](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/d1b9edb))

- **Fixed: phones.** Tapping, long-press and the menus work on Android and iOS. ([bdrive-ui#663d3ea](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/663d3ea), [bdrive-ui#549eddf](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/549eddf))

- **Fixed: crashes when Telegram clients can't be created.** With NTP enabled, an unreachable time server could crash requests. The server now falls back to the system clock. ([bdrive#4e51f10](https://github.com/BenjiThatFoxGuy/bdrive/commit/4e51f10))

- **Fixed: share links ignored sorting.** Sort, order and limit in a share URL now apply to the list. ([bdrive-ui#6851bf4](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/6851bf4), fixes [tgdrive/teldrive#568](https://github.com/tgdrive/teldrive/issues/568))

- **Fixed: downloading multiple selected files only downloaded the last one.** Selecting several files and downloading them now saves every one. ([bdrive-ui#b9f6a30](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/b9f6a30ffe2426860d2b7c408b30e2b89cd0c1a1))

- **Fixed: video player forced 16:9.** Videos now keep their own aspect ratio instead of being stretched. ([bdrive-ui#e2b31f1](https://github.com/BenjiThatFoxGuy/bdrive-ui/commit/e2b31f18fb295d8dd69cbc360ba996753d1655f7), fixes [tgdrive/teldrive#577](https://github.com/tgdrive/teldrive/issues/577))

- **Fixed: mount stream failures no longer restart the server.** Broken files and database outages at startup now produce proper errors, and reconnecting mounts can't pile up failed attempts.

## Contributing

Feel free to contribute to this project.See [CONTRIBUTING.md](CONTRIBUTING.md) for more information.

## Star History

<a href="https://www.star-history.com/#benjithatfoxguy/bdrive&Date">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=benjithatfoxguy/bdrive&type=Date&theme=dark" />
   <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=benjithatfoxguy/bdrive&type=Date" />
   <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=benjithatfoxguy/bdrive&type=Date" />
 </picture>
</a>
