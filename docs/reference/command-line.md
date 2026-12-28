# Command-line tools

All programs are in `cmd/`. Build them into `build/` with:

```sh
CGO_ENABLED=0 go build -trimpath -o build/ ./cmd/...
```

A flag may be written `-name value` or `-name=value`. An unknown flag prints the list of flags. Exit status 0 is success. The environment variables are in [Configuration](configuration.md#operator-tools).

| Program | For | Purpose |
| --- | --- | --- |
| [Services](#services) | Operators | The four long-running processes |
| [accessctl](#accessctl) | Operators | Create an invitation, for example for the first admin |
| [partitionctl](#partitionctl) | Operators | See and move the work of the engines |
| [l2-replay](#l2-replay) | Operators | Rebuild an order book at a past moment |
| [rest.sh](#restsh), [wsclient](#wsclient) | API users | Runnable examples |
| [book-verify](#book-verify), [pricing-verify](#pricing-verify) | Developers | Check one recorded case |
| [slice-stand](#slice-stand), [slice-verify](#slice-verify) | Developers | Small stand without containers |
| [telegram-fake](#telegram-fake) | Developers | Local double of the Telegram Bot API |
| [load-verify](#load-verify) | Developers | Prepare and judge load runs |
| [Other verifiers](#other-verifiers) | Acceptance scripts | Started by `make`, not by hand |

## Services

`market-data`, `arbitrage-engine`, `api` and `notifier` take no flags.

| Call | Effect |
| --- | --- |
| `<service>` | Runs until SIGTERM or SIGINT |
| `<service> health` | Asks the running process for `/health`. Status 0 when it answers 200 |
| `<service> ready` | The same for `/ready` |

`health` and `ready` call the address in `HTTP_ADDR`, so set it to the value of the running process. In the images the program is `/service`. Any other argument gives `usage: service [health|ready]` and status 1.

## accessctl

Creates an invitation directly in the database. The first admin has no other way in. It needs the database login of the API (`arb_api`).

```sh
POSTGRES_DSN=… accessctl invite -role admin -grants api,bot,channel -ttl 24h
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-role` | `member` | `member` or `admin` |
| `-grants` | `api` | Comma-separated list of `api`, `bot`, `channel`. May be empty |
| `-ttl` | `24h` | Lifetime, at most `168h` (7 days) |

It prints the ID and the expiry on the first line and the invitation token on the second. The token is shown only this once. The invited person opens `<web address>/#/register?invite=<token>`.

## partitionctl

Shows and changes which engine calculates which asset. A partition is one asset; `__consumers__` stands for the role that writes history and current signals. It needs its own database login, `arb_operator`. The login of an engine can only list.

```sh
partitionctl list
partitionctl handover [-force] <partition> <from> <to>
partitionctl bump <partition>
```

| Command | Effect |
| --- | --- |
| `list` | One line per partition: owner, first 8 characters of the serving process, epoch, time of the last change. `-` means that no process serves it now |
| `handover` | Moves a partition from one engine to another. Open signals of the old owner are withdrawn, the new owner starts with empty books |
| `bump` | Raises the epoch and lets the same owner take the partition again |

| Flag of `handover` | Meaning |
| --- | --- |
| `-force` | Move although the target engine gave no sign of life in the last 5 s. The partition then stays without calculation until that engine starts |

| Error | Reason |
| --- | --- |
| `not owned by the given instance` | `<from>` is not the owner, or the partition does not exist |
| `target instance has no recent heartbeat` | The target is not running, or cannot reach the database |
| `handover needs a different, non-empty target` | `<to>` is empty or equals `<from>`. Use `bump` |
| `unknown partition` | `bump` found no such row |

Every change is recorded in the table `arb.partition_handovers`, with the database role that made it.

## l2-replay

Rebuilds the order book of a market from the archive and prints it as JSON.

```sh
l2-replay -exchange binance -instrument BTC/USDT -at 2026-12-24T10:00:00Z
l2-replay -segment <key>
```

| Flag | Meaning |
| --- | --- |
| `-exchange`, `-instrument` | Market as in the feeds file. Required without `-segment` |
| `-at` | Moment in RFC 3339 or Unix milliseconds. Required without `-segment` |
| `-segment` | Replays one stored segment and prints its last state |

Status 0 only says that the replay ran. Read the field `exact`:

- `true`: `state` is the book at that moment, `ready` and `reason` say whether it was usable then.
- `false`: `reason` names the cause and `resume_at_ms` the next moment with an exact replay.

| `reason` | Meaning |
| --- | --- |
| `retention` | Older than the archive keeps |
| `missing_segment` | One segment of a run is not in the store |
| `archive_gap` | Nothing was recorded: before the first run or between two runs |
| `corrupt_segment` | The stored data does not match its checksum or cannot be read |
| `unsupported_format` | Written by a build with a format that this one does not know |

Status 1 means that the archive could not be read. The tool stops after 2 minutes.

## rest.sh

[docs/api/examples/rest.sh](../api/examples/rest.sh) shows the REST calls with `curl` and `jq`. It has no flags; its variables are in [Configuration](configuration.md#operator-tools).

## wsclient

[docs/api/examples/wsclient](../api/examples/wsclient/main.go) follows the live signals of one view. It reads the key from `ARB_API_KEY`.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-url` | `http://127.0.0.1:8080` | Address of the API |
| `-preset`, `-size` | empty | View. Empty: the saved view of the key's owner |
| `-asset` | empty | Shows only this base asset ID |
| `-min-net` | empty | Shows only signals with at least this net profit |

## book-verify

```sh
go run ./cmd/book-verify -venue okx -case testdata/book-replay/okx/clean/case.json
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-case` | none, required | Case file |
| `-venue` | `binance` | `binance`, `bybit`, `okx` or `bitget` |

## pricing-verify

| Flag | Default | Meaning |
| --- | --- | --- |
| `-case` | none, required | Case file under `testdata/pricing/` |

## slice-stand

Replays recorded events through the engine, the API handler and the web page in one process, without a database or a broker. It has no login, so it is for tests only.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-case` | `testdata/slice/golden-slice` | Directory of the case |
| `-addr` | `127.0.0.1:8901` | Listen address |
| `-static` | `frontend/dist` | Built web page |
| `-delay-start` | `250ms` | Pause before the replay starts |
| `-sweep-ms` | `25` | Step of the virtual clock |
| `-horizon-ms` | `1200` | Virtual time after the last event |
| `-pace` | `0` | Real milliseconds per virtual millisecond. `0`: as fast as possible |
| `-wait-start` | `false` | Waits for `POST /v1/start` |

## slice-verify

`slice-verify [<base URL> [<expected file>]]` checks a running `slice-stand`. Without arguments it calls `http://127.0.0.1:8901` and compares with `testdata/slice/golden-slice/expected.json`. It has no flags.

## telegram-fake

| Flag | Default | Meaning |
| --- | --- | --- |
| `-listen` | `127.0.0.1:18081` | Listen address. Must be a loopback IP address |

[Notifier](../decisions/notifier.md#local-verification) shows how to point a notifier at it.

## load-verify

`make qa-load` calls it. Two commands are useful alone: `render` writes the feeds, topology and partitions files of a load profile, `env` records the machine.

| Flag | Commands | Default | Meaning |
| --- | --- | --- | --- |
| `-profile` | all | `qa/load/profile.yaml` | Load profile |
| `-out` | all | none, required | Directory for `render` and `run`, file for `env` |
| `-run` | `render` | none | `steady`, `burst` or `soak` |
| `-mode` | `run` | none | `functional`, `ramp`, `overload` or `burst` |
| `-rate` | `render`, `run` | from the profile | Updates per second of each market. Not for a soak or a ramp |
| `-disk` | `env` | directory of `-out` | Disk to measure |

## Other verifiers

`lifecycle-verify`, `replay-verify`, `access-verify`, `coverage-verify` and `channels-verify` take no flags. Their scripts in `qa/` prepare the containers and pass the settings. Run them through their [make target](make-targets.md).

`metrics-verify` compares `/metrics` of running services with the [list of metrics](metrics.md). `make qa-smoke` calls it. By hand:

```sh
build/metrics-verify -feeds deploy/feeds/demo.json -topology deploy/topology/demo.json -report /tmp \
  "api=http://$(docker compose port api 8080)"
```
