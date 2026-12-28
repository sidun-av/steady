# Steady

Watches a home server: what works, how loaded the machines are, and **one** message when something breaks.

One small program instead of an uptime checker, a metrics database, a dashboard and a bot. No database to run, no dashboards to build: the screens are ready.

![Overview](docs/overview.png)

## What it does

- **Checks** — HTTP (status, text, certificate), TCP, DNS, docker containers, and push for jobs that report themselves
- **Machines** — processor, memory, temperature, network and disks, live every second and for a year back. This machine directly, others through [node_exporter](https://github.com/prometheus/node_exporter)
- **Containers** — processor and memory of each, sortable, with history
- **Internet** — download, upload, ping and jitter, every hour or when you press the button, with a year of history ([off unless asked for](#internet-speed))
- **Messages** — Telegram or a webhook. What fails together is told together, in one message that is kept current: more services, some back, all back. A short blip is not told at all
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
| `every`, `timeout`, `retries` | all | `1m`, `10s`, `1` |
| `status`, `contains`, `follow`, `insecure` | `http` | `200-399`, –, `true`, `false` |
| `server` | `dns` | the system's |
| `action` | all | – |

### Telegram

Make a bot with [@BotFather](https://t.me/BotFather), write to it once, and take your chat id from `https://api.telegram.org/bot<token>/getUpdates`. Commands: `/status`, `/mute`, `/unmute`; in a private chat any other message is answered with the status too. The bot listens to this one chat only — in a group, everybody there can press its buttons. Messages are in English or Russian (`language`).

### Jobs that report themselves

```sh
curl -fsS http://steady:8099/push/<token>               # done
curl -fsS "http://steady:8099/push/<token>?status=down" # failed
```

`/api/push/<token>` works as well, so scripts written for Uptime Kuma only need another host name.

### Internet speed

```yaml
speedtest:             # alone it turns the test on; all below it is optional
  # every: 1h          # at least 5m
  # duration: 8s       # of each direction, 2s to 1m
  # connections: 6     # at the same time
  # download: https://speed.cloudflare.com/__down?bytes=25000000
  # upload: https://speed.cloudflare.com/__up
alerts:
  speed: 500           # Mbit/s of download; off without it
```

A test opens several connections at once, leaves out the first part while TCP is finding its speed, and counts the rest. Ping is the time it takes to open a connection, jitter how much that differs from one try to the next. Tests run at a minute of their own, away from the full hour, never two at once, and a restart does not start one while the last is still fresh. With `alerts.speed` you are told after three downloads in a row below it, and once it is back.

**It costs data:** about your speed × `duration`, each way. A line of 930 down and 100 up with the defaults is about 1 GB per test: **25 GB a day, 750 GB a month** at one test an hour. With a data cap or a slow provider, set `every: 6h` or a shorter `duration`.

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

Nothing on a machine can tell that the machine is off. Set `heartbeat` to a service outside, such as [healthchecks.io](https://healthchecks.io): steady calls it every minute, and it writes to you when the calls stop.

## For other programs

- `GET /metrics` — Prometheus format. The checks have the names Uptime Kuma uses (`monitor_status`, `monitor_response_time`, …)
- `GET /api/state` — everything the page shows, as JSON
- `GET /api/history?host=Server&keys=cpu,mem&range=24h` — ranges `1h`, `24h`, `7d`, `30d`, `1y`; `n` for the number of points (20 to 600)
- `GET /api/history?speed=1&range=7d` — `down`, `up` (bit/s), `ping`, `jitter` (ms): the moments that have a result, and `null` where some are missing
- `POST /api/speedtest` with the header `X-Steady: 1` — test now: 202 started, 409 one is running, 429 too soon (`Retry-After`)
- `speed` in `/api/state` — `every` (s), `running`, `next`, `tried` (ms), `error`, and `last`: `at` (ms), `down`, `up`, `ping`, `jitter`, each `null` when it could not be measured
- `GET /metrics` also has `steady_speedtest_download_bits_per_second`, `…_upload_bits_per_second`, `…_ping_seconds` and `…_timestamp_seconds` of the last result
- `GET /healthz`

## What it is not

It has no query language, no dashboards to build and no accounts. For those, Prometheus and Grafana are the right tools.

## License

[MIT](LICENSE)
