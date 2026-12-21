# Steady

Watches a home server: what works, how loaded the machines are, and **one** message when something breaks.

One small program instead of an uptime checker, a metrics database, a dashboard and a bot. No database to run, no dashboards to build: the screens are ready.

![Overview](docs/overview.png)

## What it does

- **Checks** — HTTP (status, text, certificate), TCP, DNS, docker containers, and push for jobs that report themselves
- **Machines** — processor, memory, temperature, network and disks, live every second and for a year back. This machine directly, others through [node_exporter](https://github.com/prometheus/node_exporter)
- **Containers** — processor and memory of each, sortable, with history
- **Messages** — Telegram or a webhook. What fails together is told together, in one message that is kept current: more services, some back, all back. A short blip is not told at all
- **Buttons in Telegram** — check now, mute, and your own actions, such as restarting the service that is down

With one machine, 40 containers and 30 checks it takes about 10 MB of memory. Files on the disk have a fixed size and never grow: about 800 KB for each number of a machine, 600 KB for each number of a container or check.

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

Make a bot with [@BotFather](https://t.me/BotFather), write to it once, and take your chat id from `https://api.telegram.org/bot<token>/getUpdates`. Commands: `/status`, `/mute`, `/unmute`. The bot listens to this one chat only. Messages are in English or Russian (`language`).

### Jobs that report themselves

```sh
curl -fsS http://steady:8099/push/<token>               # done
curl -fsS "http://steady:8099/push/<token>?status=down" # failed
```

`/api/push/<token>` works as well, so scripts written for Uptime Kuma only need another host name.

### When the whole machine is off

Nothing on a machine can tell that the machine is off. Set `heartbeat` to a service outside, such as [healthchecks.io](https://healthchecks.io): steady calls it every minute, and it writes to you when the calls stop.

## For other programs

- `GET /metrics` — Prometheus format. The checks have the names Uptime Kuma uses (`monitor_status`, `monitor_response_time`, …)
- `GET /api/state` — everything the page shows, as JSON
- `GET /api/history?host=Server&keys=cpu,mem&range=24h` — ranges `1h`, `24h`, `7d`, `30d`, `1y`
- `GET /healthz`

## What it is not

It has no query language, no dashboards to build and no accounts. For those, Prometheus and Grafana are the right tools.

## License

[MIT](LICENSE)
