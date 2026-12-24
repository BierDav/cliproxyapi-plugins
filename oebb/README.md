# ÖBB timetable

`cliproxyapi-oebb.so` is the MCP server `oebb`: it finds public transport stops
and connections in Austria, with trains, Postbus and the regional associations'
buses, trams and undergrounds. The host's MCP gateway serves it, so agents call
`oebb__search_stops` and `oebb__search_connections` through `/mcp` with their
client API key. It is read-only, needs no account and buys no tickets.

It needs a CLIProxyAPI host with the fork patch "plugin-mcp"
(BierDav/CLIProxyAPI, `docs/mcp-gateway.md`, "Plugin servers"). There are no
settings besides `enabled`.

## Tools

Both answer with JSON, as structured content and as text.

### `search_stops`

`query` (the stop's name, with its town) and optionally `max_results` (1 to 20,
5 by default).

```json
{"stops": [{"id": "596082", "name": "Kaprun Ortsmitte", "modes": ["bus"], "latitude": 47.271475, "longitude": 12.757194}]}
```

The timetable suggests similar names and always finds something, also for a
name that doesn't exist. Look up a stop once, check its name and store its ID.

### `search_connections`

| Argument | Meaning |
| --- | --- |
| `from`, `to` | Stop IDs from `search_stops`. |
| `arrive_by` or `depart_after` | A time such as `2027-01-07T08:00:00+01:00`; without an offset it is Austrian time. Without either, connections from now on. |
| `max_results` | 1 to 6 connections, those closest to the asked time; 3 by default. |
| `include_stops` | Also list the stops each leg passes, as `stops`. |

```json
{
  "status": "ok",
  "connections": [
    {
      "departure": {"planned": "2026-12-24T13:28:00+01:00", "expected": "2026-12-24T13:38:00+01:00"},
      "arrival": {"planned": "2026-12-24T15:53:00+01:00", "expected": "2026-12-24T15:53:00+01:00"},
      "changes": 0,
      "cancelled": false,
      "legs": [
        {
          "mode": "train", "line": "RJX 166", "direction": "Zürich HB", "cancelled": false,
          "from": {"id": "8103000", "name": "Wien Hbf (Bahnsteige 3-12)",
                   "departure": {"planned": "2026-12-24T13:28:00+01:00", "expected": "2026-12-24T13:38:00+01:00"},
                   "platform": {"planned": "8", "expected": "8"}},
          "to": {"id": "8100002", "name": "Salzburg Hbf",
                 "arrival": {"planned": "2026-12-24T15:53:00+01:00", "expected": "2026-12-24T15:53:00+01:00"},
                 "platform": {"planned": "3", "expected": "3"}}
        }
      ]
    }
  ]
}
```

- `planned` is the timetable; `expected` is live and only there when the
  timetable has live data, so not for a date weeks ahead. `platform` is absent
  when unknown, as at most bus stops.
- `mode` is `train`, `bus`, `tram`, `underground`, `ship`, `on_call` (on
  demand, usually to be booked by phone), `walk` (without a `line`) or `other`.
- `cancelled` on a connection means that one of its legs is. `missed` on a leg
  means that delays make it unreachable from the one before. Both stay in the
  answer, so filter them.
- `arrive_by` holds for the planned arrival.
- **Check the dates.** When nothing suitable runs that day, the timetable goes
  on to the day before (`arrive_by`) or after (`depart_after`).

When there are no connections to show, the answer says why:

| Answer | Meaning |
| --- | --- |
| `{"status": "no_connection", "connections": []}` | The timetable covers the date and found nothing. |
| `{"status": "outside_timetable", "timetable": {"first_day": "2026-10-22", "last_day": "2027-12-11"}}` | The date isn't covered. `connections` is absent, so that nobody reads it as "nothing runs"; `timetable` can be too. |
| Tool error `source_unavailable: …` | The timetable is down, refused the plugin or sent something unreadable. |
| Tool error `unknown_stop: …` | One of the IDs doesn't exist. |
| Tool error `same_stop: …` | Both IDs are the same stop or next to each other. |

## The source

ÖBB has no open interface for connections. The plugin asks the one behind
ÖBB's Scotty app (HAFAS `mgate` on `fahrplan.oebb.at`), as the open-source
[hafas-client](https://github.com/public-transport/hafas-client) does and with
the app identification published there. ÖBB doesn't document it, gives no
guarantee for it and can change or close it at any time; the tools then answer
`source_unavailable`. ÖBB's
[terms of use](https://www.oebb.at/de/rechtliches/nutzungsbedingungen) allow
use for the purpose of its sites and no redistribution, and its `robots.txt`
keeps crawlers out of `/bin/`. So use it for your own trips, not for collecting
timetables.

The official alternative is
[VAO Start](https://www.verkehrsauskunft.at/start): the same coverage, free,
with a signed contract and a personal key, for up to 100 connection searches a
day.

## Build

```sh
make -C oebb test
make -C oebb build    # oebb/dist/cliproxyapi-oebb.so
```
