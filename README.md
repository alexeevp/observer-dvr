# Observer

Observer is a simple **lightweight** DVR and motion monitor for USB cameras
and network MJPEG cameras (such as an old Android phone) on Ubuntu Server: a self‑hosted surveillance (CCTV) system for a home or a
small office. It captures frames from every connected camera, detects motion, records
each incident with a 2‑second pre‑roll and sends alerts with a snapshot to
Telegram and/or Matrix. Everything is managed from a web UI on port **54654**.

- Single static Go binary, no cgo, no ffmpeg, no external services.
- Cameras are hot‑pluggable: plug or unplug a camera and it appears or
  disappears within two seconds, no restart needed.
- Network cameras that stream MJPEG over HTTP, including an old Android
  phone with the IP Webcam app, are added by URL in the web UI.
- Web UI built with Bootstrap 5, embedded in the binary, works on phones.
- Login form with a password; a session lasts two weeks.

**Install** on Ubuntu Server (or another Linux with systemd, x86‑64 or arm64)
with one command; run it again later to update:

```bash
curl -fsSL https://raw.githubusercontent.com/alexeevp/observer-dvr/main/install.sh | bash
```

It downloads the latest release, verifies its checksum, asks for the web UI
password and starts the service. Then open `http://<server-ip>:54654/`.
Other ways are in [Installation](#installation).

![Live view with five cameras](docs/screenshots/live.jpg)

## Why Observer

Most self‑hosted camera tools are either full NVR suites (motion/motionEye,
ZoneMinder, Frigate) or scripts that glue Telegram onto `motion`, `ffmpeg`
or OpenCV. Observer is built for one job, watching a few USB cameras on a
small server, and does it with nothing else installed:

- **One file to deploy.** A single static binary: no Python, no OpenCV, no
  ffmpeg, no Docker, no database. USB cameras are read directly through V4L2,
  network cameras as MJPEG over HTTP.
- **Very low footprint.** Two cameras in demo mode use about 4.5 % of one
  CPU core and 22 MB of RAM, so an old laptop or a Celeron mini PC is
  enough.
- **Fast motion detection without decoding.** Only the DC coefficients of
  the JPEG luma blocks are read, which gives a brightness map about 3×
  faster than a full decode and matches it within one brightness level.
- **Telegram and Matrix.** Alerts with a snapshot go to either or both;
  Matrix support is rare among similar tools.
- **Control from the messenger.** Mute a camera for 1 or 8 hours with a
  button under the alert, without opening the web UI.
- **Hot‑plug cameras.** Plug a camera in and it appears within two seconds;
  settings follow the camera, not its `/dev/videoN` number.
- **Detection zones** to ignore roads, trees or a neighbour's window.
- **Login alerts.** Every password login to the web UI, and failed attempts,
  can be reported to the messenger.

## How it works

| Stage | Details |
|---|---|
| Capture | Each camera is read directly through V4L2. MJPEG is preferred, so frames arrive already compressed and cost almost no CPU. Cameras that only offer YUYV are encoded to JPEG. Network cameras send MJPEG over HTTP and are used as is. The frame rate is 1–5 fps per camera. |
| Detection | Once a second (configurable: twice) a frame is analysed. Only the DC coefficients of the JPEG luma blocks are decoded: each is the average brightness of an 8×8 block, so a 1280×720 frame yields a 160×90 brightness map without a full decode. The map is scaled to a 160×120 grid. If **Detection zones** are set, only grid pixels inside them are compared. A pixel counts as changed when its brightness differs from the previous grid by more than **Sensitivity**, after removing the global brightness shift (the median change, so auto exposure does not trigger alerts). Motion is reported when the changed pixels reach **Motion threshold** percent of the detection area. If a camera produces a JPEG variant this fast path does not support (progressive, 12‑bit), Observer switches that camera to full decoding and logs it. Detection pauses for a few seconds after a camera starts or its brightness changes. |
| Recording | The last 2 seconds of frames are always kept in memory. When motion starts they are written to disk together with the following frames, until there has been no motion for 30 seconds. If motion resumes within that time, the same incident continues and the pause stays in it; otherwise only the first 5 seconds after the last motion are kept. Incidents longer than 10 minutes are split. Every frame is a separate JPEG file, so a power loss loses at most one frame. |
| Alerts | The first frame of an incident is sent to every configured messenger. **Alert cooldown** limits alerts from one camera; incidents are still recorded during the cooldown. Every alert is also written to the log with the custom `ALERT` level, which is how alerts are visible when no messenger is configured. **Alert on web login** (on by default, needs web authentication) also sends an alert on every login to the web UI with the password (user, IP address and browser) and on failed logins, at most once per 30 minutes per address. Using an existing session sends nothing. |
| Retention | The oldest records are deleted when the total size exceeds the limit, when they are older than the configured number of days, or when less than 1 GB of disk space is left. |

### Resource usage

The whole process typically stays within a few percent of one CPU core and
a few tens of MB of RAM: in demo mode, two cameras (including software JPEG
encoding of the synthetic frames) used 4.5 % CPU and 22 MB RSS. Real MJPEG
cameras need no encoding. The main CPU cost is reading JPEG data for motion
detection. A full decode of a 1280×720 frame takes 6 ms on an Apple M2 and
about 60 ms on a Celeron N4000; the DC‑only analysis used by Observer is
about 3× faster (1.9 ms on the M2) and its result matches a full decode
within one brightness level. Frames a camera sends above the configured
frame rate are handed back to the driver without being copied or
processed. Memory is dominated by the 2‑second pre‑roll buffer (up to ~1.6 MB
per camera at 1280×720, 5 fps). Disk usage while recording is
roughly 80–150 KB per frame at 1280×720: about 0.6 GB per hour of motion at
2 fps and 1.5 GB per hour at 5 fps. Nothing is written while the scene is
static.

## Web interface

- **Live** – the latest frame of every camera at 320×240, refreshed every
  second, with the capture time. Click a picture to open it full size
  (refreshed at the camera frame rate); click again to return. With a single
  camera the full‑size view opens right away.
- **Records** – incidents, newest first, filterable by camera and date. Click
  a preview to play the incident full size at its real speed (1×–8×); click
  the picture again or press Esc to return. The red mark on the timeline is
  the moment of the alert. Space or the button plays and pauses, the arrow
  keys step frames. Click the left or right edge of the picture to switch to
  the previous or next incident.
- **Settings** – per camera: title, device path, type, frame rate,
  AutoBrightness, brightness, resolution, motion threshold and sensitivity.
  Global: Telegram and Matrix credentials, alert cooldown, storage limits and
  web access. Secrets are never sent back to the browser; they are shown as
  `********` and kept unless you type a new value.
- **Logs** – live log with a minimum level filter (DEBUG, INFO, WARN, ERROR,
  ALERT).

| Records | Player |
|---|---|
| ![Records: incidents from all cameras](docs/screenshots/records.jpg) | ![Player with the alert mark on the timeline](docs/screenshots/player.jpg) |
| **Settings** | **Logs** |
| ![Camera settings with a detection zone](docs/screenshots/settings.jpg) | ![Live log with alerts](docs/screenshots/logs.jpg) |


### Camera settings

| Setting | Meaning |
|---|---|
| Frame Rate | 1–5 fps. Used for the live view and recordings. The camera is asked for this rate and extra frames are dropped. |
| AutoBrightness | On: brightness at the camera default plus automatic exposure and gain. Off: the Brightness slider sets the V4L2 brightness control. Disabled if the camera has no such control. |
| Resolution | Sizes reported by the camera for the selected format. 1280×720 is chosen by default when available. |
| Motion threshold | Share of the detection area, in percent (0.1–100), that must change to start an incident. The area is the union of the zones, or the whole frame without zones. 1.5 % is a good start; increase it if trees or rain cause alerts. Older configs with a pixel threshold are converted automatically. |
| Detection zones | Up to 16 rectangles drawn over a camera frame. Motion outside them is ignored: use them to skip a road, trees or a neighbour's window. No zones means the whole frame. The threshold is relative to the zone area, so a small zone needs a correspondingly small moving object. |
| Sensitivity | Brightness change (0–255) a pixel needs to count as changed. Lower is more sensitive. 20–30 suits most cameras; raise it for noisy cameras at night. |
| Motion analysis | Frames checked for motion per second: 1 (default) or 2. Two catch objects that cross the whole view in under a second, at twice the CPU cost. |

Settings are stored per camera, keyed by the stable `/dev/v4l/by-id` name,
so they survive reconnects and changes of `/dev/videoN` numbers. Two
identical cameras without serial numbers are told apart by their USB port
(`/dev/v4l/by-path`).

### Network cameras

Besides USB cameras, Observer reads MJPEG streams over HTTP
(`multipart/x-mixed-replace`): the stream of an IP camera or of an old
Android phone running an IP camera app. Add one in **Settings → Add network
camera** with its stream URL and, optionally, a user and password (HTTP
Basic authentication; credentials written into the URL are moved to these
fields). The frames are JPEG already, so they go to motion detection and
recording as they are, with no decoding or re‑encoding and no ffmpeg.
RTSP and H.264 cameras are not supported.

**An old Android phone as a camera.** Install
[IP Webcam](https://play.google.com/store/apps/details?id=com.pas.webcam)
and in its settings:

1. **Video preferences**: set the resolution (1280×720 is a good choice) and
   a quality of 60–70 %, and set **FPS limit** to the frame rate chosen in
   Observer. The app otherwise streams 15–30 fps; Observer drops the extra
   frames, but they still load the phone and the Wi‑Fi.
2. **Local broadcasting → Login/password**: set them, otherwise anyone on
   the local network can watch the camera.
3. Start the server and add `http://<phone address>:8080/video` in Observer.
   Give the phone a fixed address in the router.

Keep the phone on a charger, turn off battery optimisation for the app so
Android does not stop it, and if the phone allows it, limit charging to
about 80 %: a battery kept at 100 % around the clock can swell.

Resolution and brightness are set on the camera itself, so these settings
are hidden for network cameras. A network camera that stops sending data
for 5 seconds is reconnected every 3 seconds, like a USB camera, and shows
as Offline with the reason until it is back. A 1280×720 stream at 2 fps
uses about 2 Mbit/s of the network; the CPU cost is the same as for a USB
MJPEG camera.

## Notifications

**Telegram**

1. Create a bot with [@BotFather](https://t.me/BotFather) and copy the token.
2. Send any message to the bot from your account.
3. Get your numeric user ID, for example from
   [@userinfobot](https://t.me/userinfobot), and enter it as **User ID**. A
   group chat ID (negative number) works too once the bot is in the group.
4. **Proxy** is optional and used for Telegram only:
   `socks5://user:pass@host:1080` or `http://host:3128`.

**Matrix**

Enter the homeserver URL, the login and password of a bot account and the
room ID (`!abc:example.org`) or alias (`#alerts:example.org`). Observer logs
in with the password, joins the room and posts the snapshot followed by a
text message. Encrypted rooms are not supported; use an unencrypted room.

Use **Send test alert** to check the configuration. Errors appear in a
notification and in the log.

**Muting a camera from the messenger**

Motion alerts carry two mute buttons that turn off alerts from that camera
only, for 1 or 8 hours. Detection and recording go on. In Telegram they are
the **🔕 1 hour** and **🔕 8 hours** buttons under the message; in Matrix they
are the 🔕 (1 hour) and 🕗 (8 hours) reactions on the alert text. Pressing a
button again replaces the earlier mute, and a confirmation with the end time
is posted to the chat. The web UI shows the camera as muted until that time;
turning its alerts on there ends the mute early.

Observer receives the presses by polling the messenger (Telegram
`getUpdates`, Matrix `/sync`). The Telegram bot must not have a webhook set
and must not be used by another program that calls `getUpdates`. Only presses
in the configured chat are accepted; in Matrix, anyone in the room can mute.

## Installation

There are three ways: the install script, a manual install of a release, or
a build on your own machine deployed over SSH.

### Install script

Run on the server as root or as a user with `sudo`:

```bash
curl -fsSL https://raw.githubusercontent.com/alexeevp/observer-dvr/main/install.sh | bash
```

The script ([install.sh](install.sh)) downloads the latest release for the
server's architecture, checks it against `checksums.txt`, creates the
`observer` user, installs the files listed below and starts the service. On
a fresh install it asks for the web UI user name and password. If Observer
is already installed, it only replaces the binary and the systemd unit, so
running it again updates Observer and keeps the configuration and records.
To install a specific version, set `OBSERVER_VERSION`:

```bash
curl -fsSL https://raw.githubusercontent.com/alexeevp/observer-dvr/main/install.sh | OBSERVER_VERSION=0.1.2 bash
```

### From a release

Needs only `curl` on the server: Ubuntu Server 20.04+ (or another Linux with
systemd), x86‑64 or arm64. Pick the latest version on the
[Releases](https://github.com/alexeevp/observer-dvr/releases) page:

```bash
VERSION=0.1.0 ARCH=amd64   # arm64 for a Raspberry Pi with a 64-bit OS or another ARM server
curl -fsSLO https://github.com/alexeevp/observer-dvr/releases/download/v$VERSION/observer_${VERSION}_linux_$ARCH.tar.gz
curl -fsSLO https://github.com/alexeevp/observer-dvr/releases/download/v$VERSION/checksums.txt
sha256sum -c --ignore-missing checksums.txt
tar -xzf observer_${VERSION}_linux_$ARCH.tar.gz
```

Install the binary, the service user and the systemd unit:

```bash
sudo install -m 0755 observer /usr/local/bin/observer
sudo useradd --system --no-create-home --home-dir /var/lib/observer --shell /usr/sbin/nologin observer
sudo usermod -aG video observer
sudo install -d -o observer -g observer -m 0750 /etc/observer /var/lib/observer
sudo install -m 0644 deploy/observer.service /etc/systemd/system/observer.service
```

Set the web UI user and password, then start the service:

```bash
read -rsp 'Web UI password: ' P; echo; printf '%s\n' "$P" | observer hash-password > /tmp/observer.hash; unset P
sudo observer set-auth -config /etc/observer/config.json -user admin -hash-file /tmp/observer.hash && rm /tmp/observer.hash
sudo chown observer:observer /etc/observer/config.json && sudo chmod 0600 /etc/observer/config.json
sudo systemctl daemon-reload && sudo systemctl enable --now observer
```

To update, download the new archive, replace `/usr/local/bin/observer` with
`sudo install -m 0755 observer /usr/local/bin/observer` and run
`sudo systemctl restart observer`. The configuration and records are kept.

### Build and deploy over SSH

Requirements:

- Local machine (macOS or Linux): Go 1.26+, `curl`, `openssl`, `ssh`, `scp`.
- Server: Ubuntu Server 20.04+ (x86‑64), SSH access as a user with `sudo`.

Add the server to `~/.ssh/config`, for example:

```
Host cams
    HostName 192.168.1.10
    User admin
```

Then run:

```bash
deploy/install.sh cams
```

The script asks for the web UI user name and password, downloads Bootstrap
once (verified against the official checksums), runs the tests, builds a
`linux/amd64` binary and installs it:

| Path | Contents |
|---|---|
| `/usr/local/bin/observer` | binary |
| `/etc/observer/config.json` | configuration (mode 0600) |
| `/var/lib/observer/records/` | recordings |
| `/etc/systemd/system/observer.service` | systemd unit, runs as user `observer` in group `video` |

Open `http://<server-ip>:54654/`. Do not expose this port to the internet:
see [Security](#security) for remote access. If `ufw` is active, allow the
port on the local network only (adjust the subnet to yours):

```bash
sudo ufw allow from 192.168.0.0/16 to any port 54654 proto tcp
```

For an ARM server, run `GOARCH=arm64 deploy/install.sh cams`.

## Updating

```bash
deploy/update.sh cams
```

The binary is rebuilt and replaced and the service restarted. The
configuration and records are kept.

## Operations

```bash
sudo systemctl status observer
```

```bash
sudo journalctl -u observer -f
```

Reset the web password on the server:

```bash
printf '%s\n' 'new-password' | observer hash-password > /tmp/h && sudo observer set-auth -user admin -hash-file /tmp/h && rm /tmp/h && sudo systemctl restart observer
```

Remove Observer completely:

```bash
sudo systemctl disable --now observer && sudo rm -rf /usr/local/bin/observer /etc/observer /var/lib/observer /etc/systemd/system/observer.service && sudo userdel observer
```

### Profiling

To see where CPU time goes, enable the Go profiler on localhost only:

```bash
sudo systemctl edit observer
```

Add these lines in the editor and save:

```
[Service]
ExecStart=
ExecStart=/usr/local/bin/observer -config /etc/observer/config.json -pprof 127.0.0.1:6060
```

```bash
sudo systemctl restart observer
```

On your machine, open a tunnel and record a 60‑second CPU profile:

```bash
ssh -N -L 6060:127.0.0.1:6060 cams
```

```bash
go tool pprof -top -seconds 60 http://127.0.0.1:6060/debug/pprof/profile
```

When done, remove the override:

```bash
sudo systemctl revert observer && sudo systemctl restart observer
```

### Command line

```
observer [-config /etc/observer/config.json] [-listen :54654] [-data /var/lib/observer] [-debug] [-demo] [-pprof 127.0.0.1:6060]
observer hash-password          # reads a password from stdin, prints its hash
observer set-auth -user U -hash-file F [-config path]
observer version
```

`-demo` replaces real cameras with two synthetic ones whose scene shows
motion every 40 seconds. It is handy for trying the UI, notifications and
recording on any machine, including macOS:

```bash
go run ./cmd/observer -demo -config /tmp/observer.json -data /tmp/observer -listen 127.0.0.1:54654
```

## Security

Observer is meant for a local network. Keep its port closed to the internet:

- The web UI speaks plain HTTP. On an untrusted network the password and the
  session cookie can be intercepted.
- Failed logins are reported to the messenger (see **Alert on web login**),
  but they are not throttled, so a public port can be brute‑forced.

To reach the cameras from outside, use one of these:

- **A VPN** to your home network, such as WireGuard or Tailscale. This is the
  simplest and safest option.
- **A reverse proxy with TLS** (Caddy, nginx) in front of Observer, with
  Observer listening on `127.0.0.1:54654` (set `listen` in the config or
  pass `-listen`). Add rate limiting in the proxy if the port is public.
  The proxy must pass the original `Host` header (otherwise saving settings
  fails the same‑origin check) and `X-Forwarded-Proto`, so the session cookie
  is marked `Secure`. Caddy does both by default; for nginx:

  ```nginx
  location / {
      proxy_pass http://127.0.0.1:54654;
      proxy_set_header Host $host;
      proxy_set_header X-Forwarded-Proto $scheme;
  }
  ```

  Observer does not trust forwarding headers for the client address, so the
  log and the login alerts show the proxy's address.
- **An SSH tunnel** for occasional access:
  `ssh -N -L 54654:127.0.0.1:54654 cams`, then open `http://localhost:54654/`.

Other notes:

- Passwords are stored as PBKDF2‑SHA256 hashes; secrets in the settings are
  never sent back to the browser.
- `/etc/observer/config.json` holds the messenger tokens and the network
  camera passwords and is readable by the `observer` user only (mode 0600).
- Network camera streams are fetched over plain HTTP unless the URL uses
  HTTPS, so a camera password can be read by anyone on the same network.
- The service runs as an unprivileged user with systemd hardening (see
  `deploy/observer.service`).

Please report vulnerabilities privately through the repository's
**Security → Report a vulnerability** form rather than in a public issue.

## Troubleshooting

| Symptom | What to check |
|---|---|
| Camera is not listed | `ls -l /dev/v4l/by-id/` on the server; the log shows "cannot open video device" on permission problems. |
| "No signal" | The camera stopped sending frames; Observer reconnects every 3 seconds. Several MJPEG cameras on one USB 2.0 controller may exceed its bandwidth: lower the resolution or use different ports. |
| Network camera is Offline | The error under the camera title gives the reason. "access denied": check the user and password. "single picture": use the stream URL (`/video` for IP Webcam), not a snapshot URL. "no data from the camera": the phone went to sleep, lost Wi‑Fi or the app was stopped. |
| Too many alerts | Draw detection zones around the area you care about, raise Motion threshold or Sensitivity, or the alert cooldown. |
| No alerts | Look for `ALERT` lines in Logs. If they exist, the messenger settings are wrong; the log shows the reason. |

## Project layout

```
cmd/observer/        entry point and CLI commands
internal/v4l2/       minimal V4L2 capture API (ioctl, mmap)
internal/camera/     hot-plug manager, capture workers, HTTP MJPEG cameras, recorder, demo cameras
internal/motion/     frame-difference motion detector
internal/jpegx/      DC-only JPEG luma decoder, MJPEG repair, YUYV encoding, thumbnails
internal/records/    on-disk incident storage and retention
internal/notify/     Telegram and Matrix delivery
internal/web/        HTTP API and embedded UI (static/)
internal/config/     configuration file and password hashing
internal/logx/       slog handler with ALERT level and in-memory buffer
install.sh           one-command installer run on the server
deploy/              install/update scripts, build and deploy helpers, systemd unit
docs/screenshots/    screenshots used in this README
.github/workflows/   CI (vet, tests) and release builds
.goreleaser.yaml     release archives for linux/amd64 and linux/arm64
```

Run the tests with `go test ./...`.
