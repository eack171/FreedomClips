# Freedom Clips

*by Eack171*

Freedom Clips: a lightweight, free game clip and session recorder for Windows. Save the last 30 seconds with one key, record whole sessions, trim and share them, and keep your voice clear with AI mic noise removal. No account, no uploads, no watermark. Made with AI for personal use.

![The Freedom Clips library](docs/library.png)

## Download

Get **FreedomClips.exe** from the **[latest release](https://github.com/eack171/FreedomClips/releases/latest)** (Windows 10/11, x64).

1. Put it in a folder you own, such as Documents, and double-click it. Windows may say "Windows protected your PC"
   because the app isn't code-signed: click **More info → Run anyway**.
2. Launch a game. Recording starts by itself.

It's one self-contained file (about 60 MB): nothing else to download or install, and it works without internet.

## Hotkeys

| Key | What it does |
|---|---|
| Alt+F8 | Save the last 30 seconds |
| Alt+Shift+F8 | Save the last 2 minutes |
| Alt+F7 | Bookmark this moment in the session |
| Alt+F9 | Start or end a full session |
| Alt+F6 | Mute or unmute your mic in recordings |

All of them, and both clip lengths, can be changed in Settings.

## Features

### Recording
- **Starts with your games.** Finds games from Steam, Epic, GOG, Xbox, EA, Ubisoft and Riot. Add any other program yourself, or leave one out.
- **Clips, sessions, or both.** Instant clips come from a rolling buffer; sessions record from start to finish.
- **Three recording modes.** Sessions and clips keeps everything, Clips only keeps what you save with a key, and Reactions only saves by itself when you laugh or yell and throws the rest away.
- **Catches your reactions.** It can also bookmark laughs and yells in a session, or clip them alongside it. The listening happens on your PC, and it's off until you turn it on.
- **Only the game.** Pauses when you Alt-Tab, so your desktop, chats and browser stay out of recordings. Can be turned off.
- **Works with any graphics card.** Uses AMD, NVIDIA or Intel graphics to record and export, and falls back to the processor. It tests each method on your PC and picks the fastest that works.
- **HDR games** are converted to normal colors, so recordings look right everywhere.
- **720p to 4K, 30, 60 or 120 fps.** 1080p 60 by default, about 9 GB an hour.
- **Picks itself back up** if capture drops out, in the same file. Stops safely when the drive is nearly full.

### Sound
- **Separate tracks** for the game, everything else (Discord, music) and your mic, so you can turn one down later.
- **AI noise removal** for your mic: Low, Medium or High. Runs on your PC. It only affects recordings, not what friends hear.
- **Mic test** that plays your voice back with and without it.
- Optional volume leveling for quiet talking and shouting.

### Library
- Hover to preview, search, sort, filter by game, and star favorites.
- **Delete many at once.** Press **Select**, or Ctrl-click and Shift-click, then **Delete**. Deleted recordings go to the Recycle Bin.
- **Highlight reels.** Select a few clips, press **Make a reel**, put them in order, and they become one video, with or without fades.
- **Copy file**, then Ctrl+V in Discord to send it.
- Change the recordings folder and take your existing recordings along.
- An optional storage limit that removes the oldest sessions, never clips or favorites. Off by default.

![Selecting several clips](docs/select.png)

### Editor
- Zoomable timeline that shows the sound and your bookmarks. Trim instantly, or to the exact frame, and cut parts out of the middle.
- **Vertical video** for TikTok, Shorts and Reels: drag a frame to choose what stays, or keep the whole picture with blurred edges.
- **Shrink for Discord** to fit 10, 50, 100 or 500 MB.
- Export every bookmark as its own clip, play in slow motion, save a frame as a picture.
- Change each track's volume, or clean up the mic on a clip you already recorded.

![The editor](docs/editor.png)

### Themes
- **Freedom**, **Betsy Ross**, **Don't Tread on Me**, **Trump Gold**, **America 250th** and **Plain**, the same set as
  [Freedom Fan](https://github.com/eack171/FreedomFan).
- Built-in themes are locked. Copy one to make your own, with 14 colors and a choice of top bar.

![Four of the themes](docs/themes.png)

### Updates and backup
- **Update now** appears when a new build is out, with the time left and a list of what's new afterwards. Your settings and recordings carry over.
- Back up and restore your settings from a file.

## Privacy
Recordings never leave your PC. The only thing Freedom Clips contacts is this GitHub page, for updates, and automatic checks can be turned off in Settings.

## Where things are
- Recordings: `Videos\Freedom Clips`
- Settings and log: `%APPDATA%\FreedomClips`
- Video engine (unpacked from the .exe the first time it runs): `%LOCALAPPDATA%\FreedomClips\engine`

Something not working? Settings → App → **Copy report**, and paste it into an [issue](https://github.com/eack171/FreedomClips/issues).

## Building it yourself
On Linux with Go, gcc and `binutils-mingw-w64-x86-64`: `./build.sh`. It fetches FFmpeg once and packs it and the noise filter into the .exe.
The noise filter's source is in `noise-filter/`; it builds against [DeepFilterNet](https://github.com/Rikorose/DeepFilterNet)'s `libDF`,
checked out beside this folder.

## License
Freedom Clips is [MIT licensed](LICENSE). It also uses, under their own licenses:
- [FFmpeg](https://ffmpeg.org) 8.0.1 for video (GPL v3), an unmodified [build by Gyan Doshi](https://github.com/GyanD/codexffmpeg/releases/tag/8.0.1), run as a separate program
- [DeepFilterNet 3](https://github.com/Rikorose/DeepFilterNet) by Hendrik Schröter for noise removal (MIT or Apache 2.0)
- [YAMNet](https://github.com/tensorflow/models/tree/master/research/audioset/yamnet) by the TensorFlow Authors for recognising laughs and yells (Apache 2.0)
- [go-webview2](https://github.com/jchv/go-webview2) for the window (MIT)

The pictures above show made-up games, drawn for this page.
