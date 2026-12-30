# Steady

Watches a home server: what works, how loaded the machines are, and **one** message when something breaks.

One small program instead of an uptime checker, a metrics database, a dashboard and a bot. No database to run, no dashboards to build: the screens are ready.

![Overview](docs/overview.png)

## What it does

- **Checks** — HTTP (status, text, certificate), TCP, ping, DNS, docker containers, and push for jobs that report themselves
- **Machines** — processor, memory, temperature, network and disks, live every second and for a year back. This machine directly; other Linux, macOS and FreeBSD machines through [node_exporter](https://github.com/prometheus/node_exporter), Windows through [windows_exporter](https://github.com/prometheus-community/windows_exporter)
- **Containers** — processor and memory of each, sortable, with history
- **Proxmox** — every virtual machine and container with its processor, memory and last backup; a message when one stops or a backup fails ([with a token that only reads](#proxmox))
- **Internet** — download, upload, ping and jitter, every six hours or when you press the button, with a year of history and a list of the last tests ([off unless asked for](#internet-speed))
- **Messages** — Telegram, e-mail or a webhook. What fails together is told together, in one message that is kept current: more services, some back, all back. What fails much later is a new message, so it is heard. A short blip is not told at all
- **Buttons in Telegram** — check now, mute, and your own actions, such as restarting the service that is down

With one machine, 40 containers and 30 checks it takes about 10 MB of memory, and a few MB more while a speed test runs. Files on the disk have a fixed size and never grow: about 800 KB for each number of a machine, 600 KB for each number of a container or check, 900 KB for the four numbers of the speed test.

![A graph](docs/graph.png)

## Start

```sh
curl -O https://raw.githubusercontent.com/sidun-av/steady/main/docker-compose.example.yml
curl -o steady.yml https://raw.githubusercontent.com/sidun-av/steady/main/steady.example.yml
# edit steady.yml, then
docker compose -f docker-compose.example.yml up -d
```

The page is on port 8099. To see it with made-up data first: `go run ./tools/demo`.

Steady has no accounts. Set `password` in the config, or put it behind a proxy with a sign-in. The page shows addresses inside your network, so do not leave it open to the internet.

## Config

Everything is in one file, [steady.example.yml](steady.example.yml). `${NAME}` in a value comes from the environment. `steady -config steady.yml check-config` names the mistakes.

A check is asked every minute. After a failure it is asked again in 20 seconds, and only the second failure counts (`retries: 1`). At the same moment all the other checks are asked too, so the message names everything that is down.

| Key | For | Default |
|---|---|---|
| `every`, `timeout`, `retries` | all | `1m`, `10s`, `1` (push: `0`) |
| `optional` | all, and `hosts` | `false` |
| `status`, `contains`, `follow`, `insecure` | `http` | `200-399`, –, `true`, `false` |
| `server` | `dns` | the system's |
| `action` | all | – |

### Things that may be off

A laptop, a TV or a projector is off half of the time. With `optional: true` that is no outage: it is shown as off, nobody is told, and its uptime counts only the time it was on. This works for checks and for machines.

`ping` is for devices without an open port. It needs no rights of root; where the system does not allow it, the check says so (`net.ipv4.ping_group_range`).

### Machines and their disks

Every real disk is watched by itself: when it is almost full, when it is gone, and when it can only be read any more, which is what Linux makes of a disk with errors. A disk is missed once it has been there for a day, and forgotten when it has been gone for a week; one named in `disks` is missed at once and for good. Boot partitions, the system volumes of macOS, Time Machine disks and Windows partitions without a letter are left out unless `disks` names them.

A Mac tells its temperature from node_exporter 1.13 on, Windows with the collector `thermalzone` turned on.

### Proxmox

```yaml
proxmox:
  - url: https://pve.internal:8006
    token: ${PROXMOX_TOKEN}   # steady@pve!steady=…
    insecure: true            # Proxmox makes its own certificate
    # name: Proxmox
    # optional: [windows]     # names or numbers of guests that may be off
```

Shows every virtual machine and container with its processor, memory and last backup, and writes when one stops, when a backup fails, and when Proxmox itself does not answer. One address is enough for a whole cluster.

A guest that does not start with the machine («Start at boot» is off, and no high availability) may be off: nobody is told. A guest stopped by its own backup is no outage, and one that is deleted is forgotten.

Steady only reads. Give it a user of its own that cannot do more, in the shell of Proxmox:

```sh
pveum user add steady@pve
pveum acl modify / --users steady@pve --roles PVEAuditor
pveum user token add steady@pve steady --privsep 0   # shows the secret once
```

A failed backup counts until that guest has a good one. A job that never ran is not noticed.

How full the disk of a container is stands in its details; of a virtual machine Proxmox does not know it. Neither raises a message: for that, give the guest a node_exporter.

### Telegram

Make a bot with [@BotFather](https://t.me/BotFather), write to it once, and take your chat id from `https://api.telegram.org/bot<token>/getUpdates`. Commands: `/status`, `/mute`, `/unmute`; in a private chat any other message is answered with the status too. The bot listens to this one chat only — in a group, everybody there can press its buttons. Messages are in English or Russian (`language`).

### E-mail

```yaml
email:
  server: smtp.gmail.com:587   # 465 works too
  user: you@gmail.com
  password: ${SMTP_PASSWORD}   # Gmail: an app password, https://myaccount.google.com/apppasswords
  to: you@gmail.com            # or several with commas; from: is the user if it is not given
```

Beside Telegram or instead of it. An outage is one letter when it begins and one when it is over, in one thread; what fails much later gets a letter of its own, and so does a certificate that runs out. Letters wait on the disk while the internet is gone. A password is only ever sent encrypted.

`docker exec steady /steady test-messages` sends a test through everything that is set up.

### Jobs that report themselves

```sh
curl -fsS http://steady:8099/push/<token>               # done
curl -fsS "http://steady:8099/push/<token>?status=down" # failed
curl -fsS "http://steady:8099/push/<token>?status=down&msg=disk+full" # and why
```

`/api/push/<token>` works as well, so scripts written for Uptime Kuma only need another host name.

### Internet speed

```yaml
speedtest:             # alone it turns the test on; all below it is optional
  # every: 6h          # at least 5m
  # duration: 8s       # of each direction, 2s to 1m
  # connections: 6     # at the same time
  # download: https://speed.cloudflare.com/__down?bytes=25000000
  # upload: https://speed.cloudflare.com/__up
alerts:
  speed: 500           # Mbit/s of download; off without it
```

A test opens several connections at once, leaves out the first part while TCP is finding its speed, and counts the rest. Ping is the time it takes to open a connection, jitter how much that differs from one try to the next. Tests run at a minute of their own, away from the full hour, never two at once, and a restart does not start one while the last is still fresh. A fast line is known sooner, so a test ends early after 600 MB in one direction. With `alerts.speed` you are told after three downloads in a row below it, after a day without a single good test, and once it is back.

**It costs data:** about your speed × `duration`, each way, but no more than about 600 MB. A line of 930 down and 100 up with the defaults is about 700 MB per test: **3 GB a day, 85 GB a month** at four tests a day, and 500 GB a month with `every: 1h`. With a data cap or a slow provider, set `every: 24h` or a shorter `duration`.

**Cloudflare limits how much one network may test.** The limits are not published. On a fast line, several tests close together are refused (status 429) and the server asks to stay away for up to an hour. Steady waits as long as it is asked, and shows «could not measure» rather than a number. A test refused in the middle still counts when enough was measured before. If it happens often, test less often or shorter, or use a server of your own.

**Your own server:** `download` must answer a GET with many megabytes (at least 100 KB, or it is not taken for a test file), `upload` must take a POST of 25 MB (nginx: `client_max_body_size 25m`) and answer 2xx after reading it.

**What to expect of the numbers:**

- It measures the way from the machine steady runs on to the nearest Cloudflare. Wi-Fi, a 100 Mbit port or a busy processor on the way are part of the result.
- While it runs, about twice `duration`, the line is full: calls stutter, and response times of your checks go up.
- It will not be the same number another speed test shows: each has its own servers and its own way of counting.
- With `HTTP_PROXY` set the transfers go through the proxy; ping does not, and stays unknown if there is no other way.

**History from another tool** can be brought in as CSV with the columns `unix_seconds,down_bits,up_bits,ping_ms` (an empty or zero value means unknown; a line of names at the top is skipped). Results of the last 400 days are entered, nothing that is there already is written over, and the same file can be imported twice. **Stop steady first:**

```sh
docker compose -f docker-compose.example.yml stop steady
docker compose -f docker-compose.example.yml run --rm -v "$PWD/history.csv:/history.csv:ro" steady import-speedtest /history.csv
docker compose -f docker-compose.example.yml start steady
```

### When the whole machine is off

Nothing on a machine can tell that the machine is off. Set `heartbeat` to a service outside, such as [healthchecks.io](https://healthchecks.io): steady calls it every minute, and it writes to you when the calls stop. They stop too when steady itself hangs.

## For other programs

- `GET /metrics` — Prometheus format. The checks have the names Uptime Kuma uses (`monitor_status`, `monitor_response_time`, …); something `optional` that is off has the status 3, as maintenance has there
- `GET /api/state` — everything the page shows, as JSON
- `GET /api/history?host=Server&keys=cpu,mem&range=24h` — ranges `1h`, `24h`, `7d`, `30d`, `1y`; `n` for the number of points (20 to 600)
- `GET /api/history?proxmox=Proxmox&guest=100&keys=cpu,mem&range=24h` — the same for a guest: % of its processors, bytes
- `GET /api/history?speed=1&range=7d` — `down`, `up` (bit/s), `ping`, `jitter` (ms): the moments that have a result, and `null` where some are missing
- `POST /api/check?name=Photos` with the header `X-Steady: 1` — ask this check now (all of them without a name)
- `POST /api/speedtest` with the header `X-Steady: 1` — test now: 202 started, 409 one is running, 429 too soon (`Retry-After`)
- `speed` in `/api/state` — `every` (s), `running`, `next`, `tried` (ms), `error`, and `last`: `at` (ms), `down`, `up`, `ping`, `jitter`, each `null` when it could not be measured; `tests` has the last 30, with the `error` of those that failed
- `GET /metrics` also has `steady_speedtest_download_bits_per_second`, `…_upload_bits_per_second`, `…_ping_seconds` and `…_timestamp_seconds` of the last result
- `GET /healthz`

## What it is not

It has no query language, no dashboards to build and no accounts. For those, Prometheus and Grafana are the right tools.

## License

[MIT](LICENSE)
