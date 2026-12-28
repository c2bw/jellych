
<p align="center">
  <img src="html/assets/img/twitch_jellyfish_icon.svg" alt="Jellych logo" width="80">
</p>

<h1 align="center">Jellych</h1>

A lightweight server to stream Twitch livestreams via `Web-UI` and `Jellyfin` (***requires [Jellyfin Plugin](https://github.com/c2bw/jellyfin-plugin-jellych)***).

<img src="docs/images/home.jpg" alt="Jellych web UI" height="450">

## Features

- **Stream** Twitch in **Jellyfin** and **Web-UI**
- **Download** and convert Twitch VODs
- **Chat anonymously** in Web-UI, or **log in** to send messages with your Twitch account

## Configuration


Required environment variables:

- `TWITCH_CLIENT_ID` for Twitch API access, register an application on the [Twitch Developer Portal](https://dev.twitch.tv/console/apps)
- `TWITCH_CLIENT_SECRET` for Twitch API access, register an application on the [Twitch Developer Portal](https://dev.twitch.tv/console/apps)
- `SERVER_URL` publicly accessible URL where the server is reachable, also used for Jellyfin webhook
- `JELLYFIN_WEBHOOK_SECRET` shared secret expected on `X-Jellych-Secret`

Optional environment variables:

- `LOG_LEVEL` logging level (default `INFO`)
- `VOD_RETENTION_DAYS` number of days to keep downloaded VOD files (default `30`, must be a positive integer)
- `JELLYCH_API_SECRET` password required to change anything through the Web-UI or API, such as adding channels or downloading VODs. The Web-UI asks for it once per browser tab. API clients send it in the `X-Jellych-API-Secret` header or as a bearer token. It is also needed to start streams from the Web-UI, but not for Jellyfin playback. Unset by default, so anyone who can reach the server can make changes

Optional flags:

- `-addr` (default `:8080`) HTTP listen address. The Docker image health check
  probes `http://127.0.0.1:8080/health`, so container deployments must keep
  the internal listen port at `8080` or override/disable the image health check.
- `-config` (default `/data/config`) directory containing the persistent `jellych.db` SQLite configuration database
- `-vods` folder where manually downloaded VODs are saved

The VOD page can download directly as Original, H.264, HEVC, or VP9. A completed Original download can later be converted **once** to any compressed preset from its codec selector.

The live page includes read-only anonymous Twitch chat. Select **Log in** in
the chat panel to authorize the `chat:read` and `chat:edit` scopes and send
messages as your Twitch account. The user token is kept only in the current
browser tab's session storage; selecting **Log out** returns chat to anonymous
read-only mode.

## Run

### Docker Compose Example

```bash
services:
  jellych:
    image: ghcr.io/c2bw/jellych:latest
    restart: unless-stopped
    environment:
      - LOG_LEVEL=INFO
      - VOD_RETENTION_DAYS=30
      # Optional password for changes made through the Web-UI or API
      #- JELLYCH_API_SECRET=replace_me
      # https://dev.twitch.tv/docs/api/get-started/
      - TWITCH_CLIENT_ID=your_client_id
      - TWITCH_CLIENT_SECRET=your_client_secret
      - SERVER_URL=http://localhost:8080
      - JELLYFIN_WEBHOOK_SECRET=replace_me
    ports:
      - "8080:8080"
    volumes:
      - config_volume:/data/config
      - vods_volume:/data/vods

volumes:
  vods_volume:
  config_volume:
```

## Configure Jellyfin

- Dashboard > Live TV > Add Tuner Device > M3U Tuner -> Then enter the URL to your server's `/api/twitch.m3u` endpoint, e.g. `http://localhost:8080/api/twitch.m3u`
- Dashboard > Scheduled Tasks > Refresh Guide -> Every 15 minutes
- *OPTIONAL: create a library for the VODs folder*
- Install Jellyfin plugin: https://github.com/c2bw/jellyfin-plugin-jellych

### Tuner URL options

Add these options to the M3U tuner URL to choose how Jellyfin receives live
channels, e.g. `http://localhost:8080/api/twitch.m3u?playback=ts&backlog=10`.

| Option | Description |
| --- | --- |
| `playback=remux` | Default. Jellych repackages the stream with a local FFmpeg process, shared by all viewers of a channel. |
| `playback=proxy` | Passes Twitch's HLS playlist through without FFmpeg. Requires an up-to-date Jellyfin plugin. |
| `playback=ts` | Fastest start (experimental). Sends one continuous stream without FFmpeg, with a separate Twitch download per viewer. |
| `backlog=<seconds>` | Only with `playback=ts`. Seconds of recent video sent at the start, from 2 to 30 (default 14). Lower is closer to live, but leaves less buffer and can slow the start in some apps. |

After changing the URL, run **Refresh Guide** in Jellyfin. The first play of each
channel is slower, because Jellyfin has to analyze the stream again.

### Jellyfin VODs library setup

The VODs library is optional, but it allows to watch Twitch VODs in Jellyfin. To set it up, create a new library in Jellyfin and point it to the folder where VODs are saved (the `-vods` folder). After that, configure the library:

- Dashboard > Libraries > Manage Library -> remove all metadata downloaders; select only `screen grabber` for the remaining options
- Select `Prefer embedded titles over filenames` to have the VOD title displayed in Jellyfin instead of the filename (requires rescan if the VODs were already downloaded)


## Configure Twitch Chat

### Add OAuth Redirect URL

In your [Twitch Developer Portal](https://dev.twitch.tv/console/apps):

Add `${SERVER_URL}/api/chat/oauth/callback` as an OAuth Redirect URL for the same Twitch application.

For example, a deployment using `SERVER_URL=https://example.com` must register `https://example.com/api/chat/oauth/callback`.

### Log in to Twitch

Once the redirect URL is registered, you can log in to Twitch in the Web-UI by clicking **Log in** in the chat panel. The server will request the `chat:read` and `chat:edit` scopes to allow sending messages as your Twitch account.
