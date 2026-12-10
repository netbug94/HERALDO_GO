# Heraldo

Heraldo reads your **Google Tasks** and **Google Calendar** and sends each reminder to **WhatsApp** at the right time.

It is one small Go program with one dashboard. It links to WhatsApp as a linked device (like WhatsApp Web, but with no browser) and keeps everything in a single SQLite file. It runs comfortably on a Raspberry Pi, an Orange Pi or a small VM.

It is built for **personal use**: one account sends, one number receives.

> [!WARNING]
> Heraldo uses [whatsmeow](https://github.com/tulir/whatsmeow), an unofficial WhatsApp client. WhatsApp can ban accounts that use unofficial clients. Sending a few messages a day to one person is low-risk, but a spare number for the sender is the safe choice.

## How reminders work

| In Google | What Heraldo does |
|---|---|
| Task due **today** titled `[09:30] Call the bank` | Sends it at 09:30, then marks the task done in Google (only when it went out on time) |
| Task due today **without** a `[HH:MM]` time | Lists it on the dashboard so you can add a time |
| Calendar event with a start time | Sends it at the start time |
| All-day calendar event | Sends it at the all-day time on every day it covers |
| Timed task from an earlier day, still not done | Lists it in the morning summary, every day until you complete or reschedule it |

Reminders go out within a minute of their time. Up to 10 minutes late still counts as on time, and the task is marked done in Google. Later than that, the message is marked **PAST DUE** and the task stays open. Heraldo reads Google every `SYNC_INTERVAL_MINUTES` (10 by default) and works from what it saved in between, so it does not call Google's APIs constantly.

**When a reminder can't go out on time** (Heraldo or WhatsApp was down):

| Situation | What happens |
|---|---|
| Back up later **the same day** (at any hour) | Sent right away, marked **PAST DUE**. The task stays open in Google, so if you don't complete it, it's in the next morning summary |
| Its **day ended** before it could be sent (for example, due 23:30, back at 03:00) | Not sent at night. It goes in the next morning summary |

The **morning summary** is one message, at the summary time, listing everything not done with the day and time it was meant for, so you can plan your day. Nothing in it is marked done in Google, so you can give a task a new date and reuse it. Any task still open in Google with an earlier date is listed again every morning until you complete or reschedule it. Calendar events have no "done" in Google, so a missed event is listed once, the next morning. If Google is unreachable in the morning, the summary waits up to 2 hours for it, then goes out with what Heraldo knows.

A failed send is retried after 1, 2, 5, 10 and 30 minutes. While WhatsApp is disconnected, reminders wait instead of using up retries.

A daily **heartbeat** message (optional) tells you Heraldo is alive.

## Before you start

You need:

1. **Docker** with the Compose plugin on the machine that will run Heraldo.
2. A **Google Cloud OAuth client**:
   1. In [Google Cloud Console](https://console.cloud.google.com/), create a project.
   2. Enable the **Google Tasks API** and **Google Calendar API**.
   3. Under *Google Auth Platform → Audience*, add yourself as a user, then **publish the app** (set it to *In production*). Testing-mode logins expire after 7 days. You do not need Google's verification for personal use; you will just see an "unverified app" warning when you connect.
   4. Under *Clients*, create an OAuth client of type **Desktop app** and download its JSON.
3. Two WhatsApp numbers: the **sender** account you link to Heraldo, and the **recipient** that gets the reminders.

## Set up

```bash
git clone <this repository> heraldo
cd heraldo
cp .env.example .env
nano .env
```

Fill in at least `DASHBOARD_USER`, `DASHBOARD_PASSWORD`, `RECIPIENT_PHONE`, `GOOGLE_CREDENTIALS_JSON` and `TIMEZONE`. Every setting is explained in [.env.example](.env.example). Heraldo refuses to start if a required setting is missing or the password is still the example. If an optional setting has an invalid value (say `SYNC_INTERVAL_MINUTES=abc`), Heraldo starts with that setting's default and shows a warning on the **Logs** tab.

Phone numbers need the country code, but you can type them however you like: `+52 55 1234 5678`, `52-55-1234-5678` and `525512345678` all work. For Mexico and Argentina, numbers with or without the extra `1` / `9` are treated as the same.

Start it:

```bash
bash scripts/RISE.sh
```

## Open the dashboard

By default the dashboard only listens on the machine itself (`HERALDO_BIND=127.0.0.1`). From another computer, use one of these:

- **SSH tunnel:** `ssh -L 8080:localhost:8080 you@your-server`, then open <http://localhost:8080>. This also makes the Google login finish by itself.
- **Tailscale:** set `HERALDO_BIND=0.0.0.0`, restart, and open `http://<server's Tailscale name>:8080`. Only devices on your tailnet can reach it if your firewall blocks the port elsewhere.
- **Home network:** `HERALDO_BIND=0.0.0.0` makes the login page reachable by anyone on your network. Use a strong password.

Never forward the port to the internet without HTTPS in front of it (and then set `COOKIE_SECURE=true`).

## Connect your accounts

Sign in. Until both connections are set up, the dashboard opens on **Connections**.

**WhatsApp**

1. Press **Link WhatsApp**.
2. On the sending phone, go to *WhatsApp → Settings → Linked devices → Link a device* and scan the QR code.
3. If the page is open on that same phone, use **Get a pairing code** instead and type the code into WhatsApp (*Link with phone number instead*).
4. Press **Send a test message**.

The link survives restarts. You only link again if you unlink Heraldo from the phone, WhatsApp logs it out, or you delete the data volume. WhatsApp drops linked devices when the main phone stays offline for about 14 days, so open WhatsApp on the sending phone now and then.

If `SENDER_PHONE` is set, linking any other account is refused.

**Google**

1. Press **Connect Google** and approve access.
2. If the next page says *Google is connected*, you are done.
3. If the browser says the site can't be reached (normal when you are not using an SSH tunnel), copy the whole address from the browser bar, paste it into the box on the Connections tab, and press **Finish connecting**.

If the Google login ever expires, Heraldo sends you a WhatsApp message asking you to connect again.

**Disappearing messages:** reminders follow the chat's disappearing-messages timer. Turn it on or off from either phone (the sender's or the recipient's) and Heraldo picks up the change; with it off, reminders are normal messages.

## Change settings from the dashboard

The **Settings** tab changes the timezone, summary time, heartbeat (or turns it off) and all-day calendar event time. Changes apply right away and are saved in Heraldo's database. Your `.env` is never rewritten; it holds the defaults, and **Reset all to .env** goes back to them.

**Travelling?** Change the timezone on the Settings tab, or press **Use this device's timezone** from your phone once it has switched to local time. Google doesn't change the `[HH:MM]` in your task titles, so `[09:00]` means 9:00 wherever Heraldo's timezone is set. Calendar events have real times, so they are converted for you.

## Restarts and power cuts

Heraldo starts again by itself after a crash, a reboot or a power cut, as long as Docker starts at boot (`sudo systemctl enable docker`, the default on most systems). You don't link WhatsApp or connect Google again: both logins, your dashboard settings and the reminder history are kept in the `heraldo-go-data` volume. Your dashboard login survives too.

Reminders that came due while it was off follow the usual rules: same day, sent as soon as it's back (PAST DUE); earlier days, in the morning summary. Nothing is sent twice.

Boards without a clock battery (Orange Pi, Raspberry Pi) can boot with an old time until they reach a time server. If the clock is earlier than Heraldo's last run, Heraldo waits (up to 15 minutes) for it to catch up before sending anything.

`docker compose down -v` deletes the volume, and with it both logins. Plain `docker compose down` keeps everything.

## Logs and warnings

The **Logs** tab shows any warnings about your `.env` (invalid values replaced by defaults, old or unused setting names) and a live view of Heraldo's log, updated every 2 seconds. It keeps the last 500 lines in memory; the full log is in `bash scripts/LOGS.sh`. A dot on the tab means there are warnings.

## Everyday commands

| Command | What it does |
|---|---|
| `bash scripts/RISE.sh` | Build and start, or update after `git pull` |
| `bash scripts/RESTART.sh` | Restart without rebuilding; also applies `.env` changes |
| `bash scripts/LOGS.sh` | Follow the logs (Ctrl+C stops watching; Heraldo keeps running) |
| `bash scripts/BACKUP.sh` | Save everything (WhatsApp link, Google login, settings, history) to `backups/` |
| `bash scripts/RESTORE.sh` | Put the newest backup back (or pass a file: `bash scripts/RESTORE.sh backups/heraldo-….tar`). Works after a nuke or on a new machine |
| `bash scripts/NUKE.sh` | Delete Heraldo's container, image and all its data, after you type `nuke`. Only Heraldo's; `.env` and `backups/` are kept |
| `docker compose down` | Stop Heraldo (your data stays) |

For an uptime monitor, `GET /healthz/ready` answers 200 only while both WhatsApp and Google are connected (503 otherwise). `GET /healthz` only says the program is running.

All state lives in the `heraldo-go-data` Docker volume: the WhatsApp session, the Google login and the reminder history. **Treat backups like passwords**: anyone with the file can send messages as your WhatsApp account.

## Moving from the old two-service Heraldo

1. Stop the old version first, so you don't get two copies of every reminder and the ports are free: `docker compose down` in the old folder.
2. Copy your old `.env` values across. `MENSAJERO_PHONE`, `ALL_DAY_MENSAJERO_TIME` and `SUMMARY_TASK_TIME` still work, but the new names are `RECIPIENT_PHONE`, `ALL_DAY_CALENDAR_EVENT_TIME` and `SUMMARY_TIME`. `GIST_TIMEZONE_URL` is no longer used: change the timezone on the Settings tab instead.
3. Start Heraldo, then link WhatsApp and connect Google again. The old sessions can't be reused.
4. In WhatsApp's *Linked devices*, remove the old Heraldo/Chrome entry.

## Building without Docker

Requires Go 1.26 or newer.

```bash
go test ./...
go build -o heraldo ./cmd/heraldo
set -a; source .env; set +a
./heraldo
```

For a Raspberry Pi or Orange Pi from another computer: `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o heraldo ./cmd/heraldo`.

## License

GPL-3.0. See [LICENSE](LICENSE).
