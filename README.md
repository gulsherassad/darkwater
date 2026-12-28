# darkwater

Live map of ship traffic around Denmark that flags vessels whose tracking signal
goes silent, positions that look spoofed, and ships meeting at sea.

Ships broadcast their position over AIS. When one goes quiet, it may have
switched its transmitter off, or the receiver may just have missed it. Most of
this project is about telling those two apart, and measuring how well that works.

![Map of Danish waters with ship positions and AIS coverage by area](coverage-ui.png)

*Coverage around Denmark. Purple areas have ships in the Danish shore records that
the live feed never picked up. Green areas appear in both, and orange only in the feed.
The Danish records cover a full day and the feed only the sessions I recorded, so
some of the purple is down to recording time.*

## What it does

- **Dark ships:** flags a moving ship after 60 minutes of silence (watch) and
  120 minutes (alert). Only minutes when the feed was up count, and silences that
  span a feed outage aren't judged.
- **Spoofing:** flags jumps that would need more than 50 knots, and repeated jumps
  that suggest two transmitters sharing one ID.
- **Encounters:** flags two slow ships within 200 m of each other for 30 minutes,
  away from ports and crowded areas.
- **Coverage:** shows how well each area is heard, so a silence can be read in context.

## Results

### Dark-ship detection

I took real ships, deleted their feed data after a random moment to simulate a
switch-off, and measured how often each detector caught it. False alarms come from
6,410 real gaps where Danish shore stations confirm the ship was still
transmitting. The models were fitted on Nov 12 and tested on different ships on Nov 20.

| Detector | False alarms per 100 ship-hours | Caught within 1 hour |
|---|---|---|
| Reception model (α=0.05) | 8.02 | 27% |
| Gap-length model (α=0.02) | 9.16 | 88% |
| Gap-length model (α=0.01) | 1.15 | 35% |
| Timer, 30 min | 6.41 | 100% |
| **Timer, 60 min** | **0.69** | **100%** |

The simple timer won, so it is the default. The reception model is still available
with `-detector=model`. On Nov 20 it raised 32 live silences that I could check
against the shore records, and all 32 were false alarms.

### Position prediction

A small GRU predicts where a ship will be, compared with dead reckoning (assuming
it keeps its speed and course). It was trained on Nov 9 and tested on Nov 12, with
tracks thinned to match the gaps in the live feed. The hybrid uses dead reckoning
under 10 minutes or when a ship has too little history.

| Horizon | Dead reckoning median / p90 | Hybrid median / p90 | p90 change |
|---|---|---|---|
| 15 min | 0.21 / 1.84 km | 0.25 / 1.71 km | -7.2% |
| 30 min | 0.65 / 5.14 km | 0.70 / 4.63 km | -10.0% |
| 60 min | 2.15 / 13.29 km | 2.06 / 11.27 km | -15.2% |

The gain is in the worst errors, mostly ships that turn. The typical error barely changes.

[notes.md](notes.md) has the full experiment log, including what didn't work.

## Limitations

- No real dark ship has been confirmed. Detection rates come from simulated switch-offs.
- Simulated silences never end, so any timer reaches 100% once its threshold
  passes. The useful comparison is false alarms.
- The timer row uses clock time and ignores speed. The live timer skips ships that
  were nearly stopped, and its closest match in the tests caught 87% within an hour.
- The 0.69 figure is 3 false alarms in 437 ship-hours on one day, and that day also
  informed the choice of threshold.
- The 120-minute alert threshold is untested, because no test window lasted that long.
- The GRU runs in the offline evaluation only. The live map uses dead reckoning.

## How it works

```
AISStream (WebSocket) -> Go server -> detectors -> REST + WebSocket -> map
                             |
                             +-> recordings -> offline evaluation <- Danish AIS records
```

| Path | Contents |
|---|---|
| `cmd/server` | Live server: ingestion, detectors, API and map |
| `cmd/inject` | Simulated switch-off evaluation |
| `cmd/trajeval` | Position prediction evaluation |
| `cmd/alertcheck` | Checks live alerts against the Danish records |
| `internal/detect` | Dark-ship, spoofing and encounter detectors |
| `ml/` | GRU training in PyTorch, exported to ONNX |
| `web/` | TypeScript map with deck.gl and MapLibre |

## Running it

You need Go 1.27+, a C compiler (for H3), Node.js, and an
[AISStream](https://aisstream.io) API key.

```bash
git clone https://github.com/gulsherassad/darkwater.git
cd darkwater
echo "AISSTREAM_API_KEY=your_key" > .env

cd web && npm install && npm run build && cd ..
go run ./cmd/server
```

Open http://localhost:8080. Ships appear as they report in.

The `data/` folder isn't in the repo, so a fresh clone starts without the coverage
layer, coverage ratings or encounter detection. To build them, let the server
record for a while, download a day of Danish Maritime Authority AIS data that
overlaps your recordings, then run:

```bash
mkdir -p data/grid
go run ./cmd/encscan data/raw-server/*.jsonl
go run ./cmd/cells data/dma/aisdk-DAY.csv data/raw-server/*.jsonl
go run ./cmd/reception -out data/grid/reception-res6.csv data/dma/aisdk-DAY.csv data/raw-server/*.jsonl
```

Run the tests with `go test ./...`.

## Built with

Go, TypeScript, PyTorch, ONNX Runtime, deck.gl, MapLibre, H3, WebSockets

## Data

Live positions come from [AISStream](https://aisstream.io). Historical records come
from the Danish Maritime Authority.

## License

[MIT](LICENSE)
