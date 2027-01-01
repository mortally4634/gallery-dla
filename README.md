# gallery-dla

Saves web pages, posts and their media so you still have them when the
original is changed or deleted. Built on
[gallery-dl](https://codeberg.org/mikf/gallery-dl).

## Start

Download the file for your system from the
[releases page](https://github.com/mortally4634/gallery-dla/releases) and run it:

| System | File |
| --- | --- |
| Linux (Intel/AMD) | `gallery-dla` |
| Linux (ARM) | `gallery-dla-linux-arm64` |
| macOS (Apple chip) | `gallery-dla-macos-arm64` |
| macOS (Intel) | `gallery-dla-macos-intel` |
| Windows | `gallery-dla-windows.exe` |
| Windows (ARM) | `gallery-dla-windows-arm64.exe` |

```
$ ./gallery-dla
url: https://bsky.app/profile/bsky.app
```

User names work too: `@name` for X, `@name.bsky.social` for Bluesky,
`@name@server` for Mastodon.

On macOS and Linux you may first need `chmod +x FILE`. The files are not
signed: macOS asks you to allow them under System Settings > Privacy &
Security, and Windows may show a SmartScreen warning.

The first run lists what else is needed (Python, yt-dlp, Pillow, Tor, and ffmpeg
and Deno if you do not have them) and asks before downloading it. Everything comes
from the projects' own servers and is checked against a fixed checksum. If you
say no, pages can still be saved, but without gallery-dl's media and your
browser's cookies.

## What a save contains

Every save is one dated folder, placed in the folder you run the program from:

```
2026-12-31_22-27-23/
  index.html     opens offline, with images and styling
  page.html      the page exactly as the site sent it
  Files/         what the page shows, and profile pictures
  Media/         full-size media, as lossless files
  Posts/         one .json per post with everything the site said about it
  Metadata/      one .json per media file (--metadata off to leave out)
  details.json   link, time, title, author, and a checksum for every file
```

A folder is only there if something is in it. All media sits directly in
`Media/`; if two files have the same name, the second becomes `NAME.2.png`. A
`directory` in your own gallery-dl configuration still makes folders. `open all` at the prompt makes and
opens a list of the saves in the current folder.

To always save to the same place, use `set folder PATH`. Saves are then sorted
into folders by site and page, like `bsky.app/profile_bsky.app/DATE/`. The same
happens in `Archive/`, which is used when you start the program from its own
folder.

Saving a link again adds a new dated folder. Files that did not change are
stored only once, also across folders on the same drive: a copy of every file is
kept in `Archive/.store/` next to the program. After deleting saves, run
`prune` to free that space.

Posts are compared with your earlier saves of that link, and you are told how
many are new, edited or gone. Gone posts are only reported if both saves ran to
the end with the same feed options and no limits.

How posts are shown:

| Option | Default | |
| --- | --- | --- |
| `--theme` | auto | `dark`, `light`, or `auto` to follow your system |
| `--order` | site | `newest` or `oldest` first, or the site's own order |
| `--per-page N` | 500 | split long feeds into pages, 0 for never |
| `--export` | off | also write `posts.txt`, `posts.csv` or `all` |

## Quality

The largest version a site offers is downloaded, or the original file where the
site gives it out. Files keep the name they have on the site. Some sites only
have names made by the site (X, Bluesky), and video sites have none, so you get
the title and ID.

Files that are not in a lossless format are then converted:

| Downloaded | Becomes |
| --- | --- |
| `.jpg`, lossy `.webp`, `.avif` | `.png`, every pixel the same |
| lossy animated `.webp` | lossless `.webp` |
| `.mp4`, `.webm`, `.flv` and other videos | `.mkv` with the same picture and sound data, not re-encoded |
| Pixiv and Danbooru animations | `.mkv` with the original frames |
| `.png`, `.gif`, `.mkv`, `.mov`, `.avi` and the rest | stays as it is |

Every converted file is compared with its source. If it is not exact, or cannot
be converted (sound files, HEIC, CMYK pictures), you keep the download and the
report says so. This cannot bring back detail the site already threw away. It
only makes sure nothing more is lost.

The downloaded files stay in `Archive/.store/`, and `details.json` names the one
behind each converted file. This takes space: a `.png` is often two to five
times the size of its `.jpg`, and videos are stored twice.

| Option | Default | |
| --- | --- | --- |
| `--lossless` | on | `off` keeps files as downloaded. `full` also re-encodes videos to FFV1, which makes them 10 times as large or more and not playable in browsers |
| `--names` | original | `site` for gallery-dl's names, which often include the post's ID, or a pattern |
| `--ugoira` | mkv | animations: `off` for a `.zip` of smaller frames, or `webm`, `mp4`, `gif` |

DeviantArt gives out about 10 original files a week. After that you get the
largest picture it shows.

## Sites

Any link works. On top of that:

- **Social media:** X, Instagram, Bluesky, Mastodon, TikTok, Facebook, Reddit,
  Pinterest, Tumblr, Weibo and VK show nothing without scripts, so you get a
  readable page made from the posts themselves, including text-only ones.
  Several of them need you to be logged in.
- **Patreon:** creators and posts your account can see. Needs you to be logged
  in with your browser.
- **Telegram:** public channels, without the app.
- **Lemmy:** posts, communities and users.
- **Video sites:** YouTube, Twitch, SoundCloud and others through yt-dlp.
- **Galleries:** the 250+ sites gallery-dl supports.
- **`.onion` links:** always through Tor. If Tor is not running, it is
  started. Without Tor they are refused, so the address never leaks.

Threads only gets its bare page saved, because it shows no posts to logged out
visitors. Pages behind a "checking your browser" screen cannot be saved.

## Feeds

When you enter an X or Bluesky profile, you are asked what to keep. Enter keeps
the answer in brackets, and your answers are remembered. `set ask off` stops
the questions. The same choices as options:

| Option | Default | |
| --- | --- | --- |
| `--text-posts` | on | posts without media |
| `--reposts` | off | what the account reposted |
| `--own-replies` | self | its replies: `self` (its own threads), `all` or `none` |
| `--quoted` | off | posts it quotes |
| `--stop-after N` | 0 | stop after N posts in a row that you already have |
| `--wait-requests` | 1.5 on X | seconds between requests |

A link to a single post always saves that post and what it quotes. With
`--stop-after`, a save holds only the new posts and the last few known ones, so
use it once you have a full save. Posts without media do not count towards N.

## When a site gets in the way

| What happens | What is done |
| --- | --- |
| The site limits requests | All downloads from it wait as long as it asks for, or longer each time if it does not say, and go on more slowly |
| The connection is lost | Waits until it is back |
| The site's server has errors | Tries again for up to 10 minutes in all |
| YouTube limits the session | Waits and asks for the same video again, instead of skipping the rest |

`--patience MINUTES` sets how long to wait without getting anywhere, normally 60.
After that, what there is gets saved. Save the link again later to get the rest:
files you already have are not downloaded again.

Limits are waited out, not avoided. Where a site asks for proof that you are not
a robot, or locks your account, only you can help, in your browser. Saving a lot
while logged in can get an account limited. `--wait-requests` and `--wait` make it
slower from the start.

## Options

Type `options` at the prompt to see and change all of them. They are
remembered. Before each save, the prompt prints the command that does the same
without any setup:

```
To run this again without setup, run:
  ./gallery-dla --mode page --threads 32 https://example.com/
```

Every step is logged while it happens: requests, posts, downloads, conversions.
Cookies, passwords and the keys in addresses are left out. `--output normal`
only shows problems and the result, `quiet` only errors, and `--debug` adds what
gallery-dl does inside. Its lines are shown as they are, so read them before you
share them.

`./gallery-dla --help` lists everything. gallery-dl's own options work as
well, and `./gallery-dla gallery-dl ...` runs plain gallery-dl.

| Command | |
| --- | --- |
| `login SITE` | remember a user name and password |
| `list` | show all saves in the current folder |
| `verify` | check saves for damaged files |
| `prune` | free the space of saves you deleted |
| `setup` | download the requirements |

## Logins

Cookies come from your default browser, which is detected by itself. Choose
another one with `--browser firefox`, or turn this off with `--browser none`.

Cookies are kept current while a save runs. The browser is checked for newer
ones every 3 minutes, and at once when a site refuses a request. The save then
goes on where it was. If that is not possible, the link is tried once more from
the start. If the browser has nothing newer, you are told where to log in. The
browser can stay open.

Some sites replace cookies during a save without the browser knowing. Those are
kept in `.credentials` and used next time, until the browser has newer ones. If a
site logs you out without saying so, the save is marked as partly saved. Should it forget
your login, for example because it clears cookies when it closes, the login kept
in `.credentials` is used until it expires.

Cookies and passwords are kept in `.credentials/` next to the program, readable
only by you, and are never written into a save. Passwords are stored as plain
text, so do not share that folder. A page saved while you are logged in can
still show your name or private content.

## Build

Needs Go 1.26+ and Python 3.9+.

```
python3 .src/build.py          # all systems, into releases/VERSION
python3 .src/build.py local    # this system
cd .src/app && go test ./...
python3 .src/engine/test_engine.py
python3 .src/engine/test_guard.py
python3 .src/engine/test_convert.py   # needs Pillow and ffmpeg
```

## Licence

- `.src/app`, the program itself: Apache License 2.0, see `LICENSE`.
- `.src/gallery-dl` (gallery-dl, by Mike Fährmann and contributors) and
  `.src/engine` (the adapter that loads it): GNU GPL version 2, see the
  `LICENSE` files there.

The executables contain both. gallery-dl runs as a separate program.
