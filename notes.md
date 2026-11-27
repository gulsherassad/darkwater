# darkwater — measured findings

## DMA ground truth (aisdk-2026-11-09, Danish shore network)
- 16.1M rows/day, 3,016 ships, 9.3M rows kept after cleaning
- 33% of rows are duplicates (same broadcast logged by several shore stations)
- How often ships really transmit (gap between messages from the same ship):
  - 92% of gaps < 30 s; median falls in the 10–30 s bucket
  - 3.15% in 2–5 min (anchored/moored ships report less often, per the AIS standard)
  - only 0.06% of gaps > 15 min
- Parser: 2.7 GB CSV in 12 s (~1.3M rows/s), constant memory (streams row by row)

## AISStream feed (live, Denmark bounding box)
- ~2.8 messages/s ≈ 240k/day vs DMA 16.1M/day → feed delivers ~1.5% of transmissions (areas not identical, rough figure)
- Typical gap per ship in the feed: 1–3 min (vs 10–30 s real) → feed passes on roughly 1 in 5–10 messages
- Gaps cluster at round minutes (1m, 2m, 3m) → feed appears to throttle per ship
- Conclusion: silences in the feed are mostly the feed, not the ships

## Live map
- Viewport filtering: snapshot 19.3 KB (zoomed out) → 2.7 KB (Copenhagen) = 86% smaller

## DMA vs feed cross-check (2026-11-09, 19:35–19:40 UTC)
- Clock: offsets peak at 0s / -1s → DMA timestamps are UTC (DMA truncates to whole seconds, hence -1s)
- 76.6% of moving feed positions also appear in DMA; 148 of 566 feed ships absent from DMA entirely
  → DMA covers Danish waters only; Swedish/German/Norwegian parts of the bounding box are outside its coverage
  → DMA is ground truth only where DMA itself has coverage; reception model must account for this
- 5-minute window: DMA saw 1,899 ships, feed 566, both 418 → feed saw 22% of DMA's ships

## H3 grid (res 6, ~36 km² cells), DMA 2026-11-09 vs all feed recordings so far
- 4,130 cells with data: both 614, DMA only 3,465, feed only 51
- NOT a fair coverage comparison yet: DMA = 24 h, feed = a few short sessions
- 51 feed-only cells = waters outside DMA's coverage (Sweden/Germany/Norway), confirms Step 3
- Busiest cells: ~100–112 distinct ships/day in DMA

## Coverage map (H3 res 6)
- DMA-only cells trace the traffic separation schemes (Skagerrak, Kattegat, Great Belt, Bornholm)
- Hard western edge of DMA coverage in the North Sea = range limit of DMA shore receivers
- Feed-only cells at the fringes: southern Norway, Karlskrona, Wadden Sea

- 80-min run (2026-11-12, ~18:53–20:15 UTC): ship count plateaus at ~1,160 after ~1 h;
  median per-ship gap stabilizes at ~3–4 min (early readings biased low by censoring)
  → vs DMA's 10–30 s, feed passes on roughly 1 in 10–20 messages per ship
- Rate steady at ~3 msg/s throughout → looks like a fixed cap on AISStream's side

## Trajectory baselines (DMA 2026-11-09, test = after 18:00 UTC, moving ships ≥ 3 kn)
| horizon | n | stay-put median / p90 | dead reckoning median / p90 |
|---|---|---|---|
| 5 min  | 13,816 | 1.32 / 2.01 km  | 0.02 / 0.31 km |
| 15 min | 13,283 | 4.46 / 6.64 km  | 0.15 / 1.93 km |
| 30 min | 12,562 | 9.01 / 13.28 km | 0.59 / 5.28 km |
| 60 min | 11,266 | 17.70 / 26.17 km| 2.63 / 13.48 km |
- Error is heavily skewed: median tiny, p90 10–20× larger → turning ships cause most error
- Target metric for ML: p90, not median
- Stay-put 60-min median 17.7 km ⇒ typical moving ship ~9.6 kn (sanity check)

## Trajectory training data (DMA 2026-11-09)
- Splits by time, no leakage across boundaries: train 00–15 UTC (264k), val 15–18 (52k), test 18–24 (47.5k)
- 10-point history (≤ 15 min), positions relative to current point, course as sin/cos; target = displacement at horizon
- Exported set covers ~93% of harness questions (needs full history); Python reproduces Go's dead-reckoning numbers → format verified

## Residual GRU (hidden 64, Huber loss, early stop on val p90; trained 00–15 UTC Nov 9)
| horizon | DR median / p90 | GRU median / p90 | p90 change |
|---|---|---|---|
| 5 min  | 0.02 / 0.26 km | 0.11 / 0.36 km | +37.6% |
| 15 min | 0.14 / 1.80 km | 0.25 / 1.62 km | −10.4% |
| 30 min | 0.56 / 5.18 km | 0.72 / 4.53 km | −12.5% |
| 60 min | 2.52 / 13.47 km| 2.57 / 11.30 km| −16.1% |
- GRU wins the tail (turns) at ≥ 15 min, loses at 5 min (adds small noise to near-perfect straight-line predictions)
- Decision: hybrid — dead reckoning < 10 min, GRU ≥ 10 min
- ONNX export verified against PyTorch (max diff 6.7e-6 km at batch 2000), 76 KB
- Caveat: same-day train/test; cross-day test pending (Nov 12 data)

## Official trajectory results (Go harness, full test set 18–24 UTC Nov 9, 50,927 questions)
| horizon | DR median / p90 | hybrid median / p90 | p90 change |
|---|---|---|---|
| 5 min  | 0.02 / 0.31 km | 0.02 / 0.31 km | 0% (DR) |
| 15 min | 0.15 / 1.93 km | 0.26 / 1.73 km | −10.3% |
| 30 min | 0.59 / 5.28 km | 0.75 / 4.60 km | −12.9% |
| 60 min | 2.63 / 13.48 km| 2.64 / 11.55 km| −14.3% |
- Hybrid = dead reckoning < 10 min, GRU ≥ 10 min; never worse than DR
- Go ONNX results match Python within ~2 points → no training/serving skew; 0 model errors
- GRU falls back to DR when history is incomplete (3,676 calls)
- Caveat: same-day test; cross-day test pending

## Cross-day test (model trained Nov 9, tested Nov 12 18–24 UTC, 44,273 questions)
| horizon | same day (Nov 9) | unseen day (Nov 12) |
|---|---|---|
| 15 min | −10.3% | −7.6% |
| 30 min | −12.9% | −12.3% |
| 60 min | −14.3% | −13.8% |
- Gains hold on an unseen day → model learned general turning patterns, not one day's voyages
- 0 model errors; Nov 12 DMA stats nearly identical to Nov 9 (15.97M rows, 2,825 ships, 92.3% gaps < 30 s)

## Reception model (Nov 12, 99 feed-alive minutes, H3 res 6, prior strength 20)
- Split ships by FNV hash of MMSI (parity split was biased: big ships' MMSIs end in zeros → even)
- Overall hearing chance 8.6%/min; per-cell spread 1.4% (10th pct) → 6.2% (median) → 20.9% (90th pct)
- Silence needed to flag (good / typical / poor): α=0.05 → 13 / 48 / 206 min; α=0.01 → 20 / 73 / 316 min
- False alarms on eval ships (all confirmed transmitting by DMA), 3,004 gaps over 1,145 ship-hours:
  - naive ≥ 20 min: 35 vs model α=0.01: 3 → 91% fewer at same good-coverage sensitivity
  - naive ≥ 15 min: 72 vs model α=0.05: 22 → 69% fewer while flagging sooner (13 min)
- Limitation: can only detect short dark periods where feed coverage is good
- Preliminary: small sample; re-run with more recorded hours

## Reception model v2: DMA presence interpolated across gaps ≤ 15 min
- Bug found via SWAN ATLANTIC false alarm: DMA hears ships sporadically at its fringe → model only counted
  DMA's good-reception minutes → overestimated feed hearing chance (selection bias)
- 32% of present ship-minutes were missing from DMA (62,055 of 191,797 interpolated)
- Hearing chance 6.1%/min overall; 0.7% (10th pct) / 3.0% (median) / 18.9% (90th pct)
- False alarms, 3,924 gaps over 1,665 ship-hours:
  - naive ≥ 15 min: 213 vs model α=0.05 (flags at 15 min in good coverage): 55 → 74% fewer (matched)
  - naive ≥ 20 min: 132 vs α=0.01 (22 min): 15 → 89% fewer
  - naive ≥ 30 min: 40 vs α=0.001 (33 min): 5 → 88% fewer
- Feed-outage rule: silences spanning > 5 min of feed downtime aren't judged (removed 15 false flags in gapscan)
- gapscan at α=0.01: 3 of 150 judged ships flagged ≈ chance level (multiple testing) → live: watch α=0.01, alert α=0.001

## Live detector, overnight run (Nov 17 22:31 → Nov 18 12:23 PT)
- Laptop slept ~23:13–09:40: every scan "0 judged" → feed-outage rule prevented ~1,100 false alerts on wake
- Receiver survived repeated drops, network unreachable, and an IP change (moved networks); backoff capped at 1 min
- Steady state: ~110–160 ships judged per 30 s scan; watch 0–2, alert 0–2 (brief), mostly 0 — consistent with multiple-testing expectations
- Gap: monitor logs only counts → need per-ship alert event log to verify against DMA (Step 3)
- Recorded ~3 h of Nov 18 UTC overlap → rerun reception model with aisdk-2026-11-18 (~Nov 21)

## Live alerts UI + event log (test run, watch α=0.3)
- Map: amber/red ships, line + ring at projected position, clickable alerts list, HUD count
- Event log (data/alerts/*.jsonl): open / escalate / deescalate / reappeared / cleared, with missKm on reappearance
- Test run: 4 ships flagged, all reappeared within ~6 min; projection miss 5 m, 37 m, 112 m, 866 m
  → dead reckoning accurate over short gaps; ferry leaving harbour (turning/accelerating) had largest miss
- Double-ended ferries (DEUTSCHLAND): heading ≠ course by ~180° → projection must use course, never heading
- Pattern spotted: nearby ships going silent together → likely receiver hiccup (future: correlated-silence suppression)

## Spoofing scan (data/raw-server, Nov 2026)
- 28,608 positions / 1,552 ships → 2 teleports (1 ship), 0 identity clashes
- ALICE 244790715: 2 teleports at 2,509 kn = single bad fix out and back (GPS glitch)
- Future: tell clash vs glitch apart by checking whether the far positions form their own consistent track

## Encounter scan (3.2 h, data/raw-server)
- v1 mask (AIS "moored" status only): 548 encounters, 217 candidates/scan. Small harbours (FN/VG fishing boats) never report moored; n boats at one quay = n(n-1)/2 pairs
- v2 mask (3+ distinct ships < 0.5 kn per ~1 km square): 159 port squares, 86 candidates/scan, 32 encounters (-94%)
- Remaining 32 = rescue/pilot boats at 2-boat bases, same pairs both sessions. Indistinguishable from STS by position alone → need ShipStaticData (type, draught)
## Sparse GRU for the live feed (features sparse-v2)
- Live gaps (cmd/livegaps, 14 recordings, 30,210 gaps ≤ 2 h, 1,726 ships): p10 59 s / p25 98 s / median 189 s / p75 430 s / p90 20 min
- Dense GRU needs 10 fixes in 15 min → on live-density tracks it falls back to DR on 100% of questions
- Sparse recipe: last 6 fixes within 90 min, + gap since previous fix per point (47 inputs vs 65)
- Training: Nov 9 DMA thinned with live gaps (3 passes, seeds 1–3), truth from the full track; train 240k / val 48k / test 57k
- Same-day test (Nov 9 thinned) p90 vs DR: 15 min −9.3%, 30 min −15.2%, 60 min −17.6%; 5 min +31% (hybrid uses DR there)
- Cross-day, Go harness (Nov 12 18–24 UTC thinned, seed 99, 19,834 questions), hybrid p90 vs DR:
  | horizon | DR p50 / p90 | hybrid p50 / p90 | p90 change |
  |---|---|---|---|
  | 15 min | 0.21 / 1.84 km | 0.25 / 1.71 km | −7.2% |
  | 30 min | 0.65 / 5.14 km | 0.70 / 4.63 km | −10.0% |
  | 60 min | 2.15 / 13.29 km| 2.06 / 11.27 km| −15.2% |
- 0 model errors; sparse falls back to DR on 3,272 direct calls (fewer than 6 fixes in 90 min)
- Dense pipeline unchanged after refactor: Nov 9 eval reproduces −10.3 / −12.9 / −14.3% exactly
- Hybrid path coverage (same run; trajeval now prints this):
  | horizon | n | DR (<10 min) | dense GRU | sparse GRU | fallback (DR) |
  |---|---|---|---|---|---|
  | 5 min  | 5,351 | 100% | 0% | 0% | 0% |
  | 15 min | 5,178 | 0% | 0% | 83.4% | 16.6% |
  | 30 min | 4,899 | 0% | 0% | 83.6% | 16.4% |
  | 60 min | 4,406 | 0% | 0% | 83.5% | 16.5% |
- Only questions the sparse GRU answered (DR vs GRU on the same questions):
  | horizon | n | DR p50 / p90 | GRU p50 / p90 | p90 change |
  |---|---|---|---|---|
  | 15 min | 4,317 | 0.20 / 1.76 km | 0.25 / 1.58 km | −9.9% |
  | 30 min | 4,097 | 0.64 / 5.04 km | 0.69 / 4.41 km | −12.4% |
  | 60 min | 3,678 | 2.14 / 13.19 km | 2.04 / 10.82 km | −18.0% |
- Overall hybrid gains (−7.2 / −10.0 / −15.2%) are diluted by the ~16.5% fallback questions, which are also harder
  (DR p90 on them: 2.29 / 5.75 / 14.31 km vs 1.76 / 5.04 / 13.19 km where the GRU runs)
- Future work: K=4 or zero-padded sparse variant (new feature version + retrain) to cover the ~16.5% fallback questions

## Synthetic switch-off injection (cmd/inject, DMA Nov 12 + data/raw/2026-11-12T*.jsonl)
- Method: held-out ships (FNV split), reception model refit on fit-set ships only (prior 20, 6.1%/min overall);
  random switch-off time T per ship × 5 seeds where DMA shows ≥ 3 kn at T and presence for 2 h after; feed fixes after T deleted;
  detect.ScoreGap scored minute by minute from T, unchanged. Watch ends at end of feed data or a feed outage (> MaxFeedDownMin) = censored, not missed.
  Detection rates are Kaplan–Meier; n = injections detected by then or still under watch.
- Controls: 2,012 real feed gaps on 160 held-out ships where DMA shows present + moving (≥ 1 kn) throughout; 119.9 ship-hours watched
- n: 765 injections (153 eligible ships of 1,135); 496 censored at end of feed, 269 at the 17:48–18:53 feed outage, 0 watched the full 6 h; longest watch 81 min
  → ≤ 2 h rates and medians are NOT estimable from this data (needs a longer DMA/feed overlap: Nov 18)

| rule | alarms | per 100 h | ≤ 30 min (n) | ≤ 1 h (n) | median |
|---|---|---|---|---|---|
| model α=0.05   | 3  | 2.50  | 22.8% (296) | 31.0% (175) | not reached |
| model α=0.01   | 0  | 0     | 15.3% (285) | 24.8% (149) | not reached |
| model α=0.001  | 0  | 0     | 1.3% (278)  | 13.8% (120) | not reached |
| model α=0.0001 | 0  | 0     | 0.0% (276)  | 7.6% (110)  | not reached |
| naive ≥ 15 min | 36 | 30.03 | 100% (491)  | 100% (491)  | 13 min |
| naive ≥ 30 min | 5  | 4.17  | 100% (303)  | 100% (303)  | 28 min |
| naive ≥ 60 min | 0  | 0     | 0% (276)    | 100% (119)  | 58 min |
- 0 alarms in 119.9 ship-hours only bounds the rate at < 2.5 per 100 h (95%): controls too small to separate α ≤ 0.01 from naive ≥ 60 min
- Matched false alarms: α=0.05 (2.5/100 h) vs naive ≥ 30 (4.2/100 h): 31% vs 100% within 1 h; α ≤ 0.01 vs naive ≥ 60 (both 0 alarms): 8–25% vs 100%
- By reception at T (α=0.001, ≤ 1 h; terciles of cell hearing chance among judgeable cells):
  poor < 9.9%: 7.4% (n=12) · median 9.9–16.6%: 34.8% (25) · good ≥ 16.6%: 23.6% (28) · cell < 30 ship-min data: 6.1% (55)
- Main finding: 458 of 765 injections (60%) start in cells with < MinCellData ship-minutes in the fit-set model → those silences
  are mostly never judged. The reception model is data-starved (99 feed minutes; live model has ~2× the data, same problem)
- On this data the naive rule detects far more at equal measured false alarms; the model's false-alarm advantage (notes above:
  −74…−89% at matched sensitivity) can't show here because 120 control ship-hours can't measure rates < 2.5/100 h
- Next: rerun with aisdk-2026-11-18 + Nov 18 data/raw-server recordings (longer overlap); refit reception on more feed hours
  before trusting α-based detection rates

## Fallback timer (internal/detect, server -fallback, default 90)
- Model can't judge unknown cells (60% of Nov 12 injections, 31% of Nov 20 ones started in cells < 30 ship-min) → those silences were never flagged
- Rule (detect.Timeout): last fix ≥ MinSpeedKn, feed-outage rule as for the model (> MaxFeedDownMin down → no judgement),
  ≥ 90 **live** minutes of silence (feed alive AND projected position inside the study area = feed bbox, capped at MaxSilence),
  and the model judged < 50% of those live minutes → watch, reason "timeout"
- Why "< 50% judged" and not "JudgedMinutes == 0": if the model scored most of the silence and still didn't flag it, reception there
  is poor enough to explain it; overriding would reintroduce naive-timer false alarms exactly where the model is meant to stop them
- Why only in-area minutes: ships sailing out of the bbox go silent for good; without this every ship leaving the box would fire
- Alert/Event JSON now carry `reason` ("model" | "timeout"); ScoreGap unchanged

## Nov 20 DMA/feed overlap (data/raw-server/2026-11-20T*.jsonl)
- Feed actually alive 314 min (3.2× Nov 12's 99), in pieces: 23:59–00:37, 04:47–06:34, 18:42–20:01, 21:03–23:28 (T22 with reconnects)
- Longest unbroken stretch 108 min (04:47–06:34); longest window with ≤ 5 down minutes 113 min → caps every watch; ≤ 2 h rates unmeasurable

## Reception model, Nov 20 (cmd/reception -out data/grid/reception-res6-2026-11-20.csv; live model NOT replaced)
- 603,723 present ship-minutes (419,752 DMA fixes, 183,971 = 30.5% interpolated across DMA gaps ≤ 15 min); fit 297,325 / eval 306,398
- Overall hearing 5.8%/min (Nov 12: 6.1%); 925 cells ≥ 30 ship-min: 0.4% (10th) / 2.9% (median) / 19.7% (90th) — Nov 12: 0.7 / 3.0 / 18.9
- Silence to flag (good / typical / poor): α=0.05 → 14 / 101 / 798 min; α=0.01 → 22 / 155 / 1227; α=0.001 → 32 / 232 / 1841
- False alarms on eval ships, 12,239 feed gaps over 5,107 ship-hours (4.4× Nov 12's 1,145):
  - naive ≥ 15: 681 (13.3/100 h) vs α=0.05 (14 min in good cells): 241 (4.7) → 65% fewer
  - naive ≥ 20: 391 (7.7) vs α=0.01 (22 min): 79 (1.5) → 80% fewer
  - naive ≥ 30: 125 (2.4) vs α=0.001 (32 min): 24 (0.5) → 81% fewer
  - naive ≥ 60: 7 (0.1); ≥ 90: 0
- 81.5% of eval ship-minutes are in judgeable cells (fit-set model)

## Stability: Nov 12 model (data/grid/reception-res6.csv, all ships) vs Nov 20
- Cells ≥ 30 ship-min on both days (623): Pearson 0.80, Spearman 0.86; |diff| median 1.4 pp, p90 10.9 pp;
  Nov 20 / Nov 12 median ×0.79 (p10–p90 ×0.28–×1.68); 60% within a factor of 2; 8% |z| > 3 (binomial, overstated: minutes within a ship correlate)
- Cells ≥ 300 ship-min on both (113): Pearson 0.93, Spearman 0.94; |diff| median 0.7 pp, p90 3.4 pp; median ×0.75; 57% within ×2; 16% |z| > 3
  → ranking of cells is stable; levels are ~20–25% lower on Nov 20 (feed throttling varies by day?) and individual cells can move ×2–3
- Same Nov 20 eval gaps scored with the Nov 12 model: α=0.05 279 (5.5/100 h), α=0.01 65 (1.3), α=0.001 8 (0.2)
  vs Nov 20 fit-set 241 / 79 / 24 → mixed: more at α=0.05, fewer at α ≤ 0.01; out-of-day use doesn't inflate false alarms
- Nov 12 model judges 85.7% of Nov 20 eval ship-minutes (fit-set: 81.5%)
- Injection with the Nov 12 model (cmd/inject -model): fewer alarms (α=0.01: 16 vs 22) and lower detection (≤ 1 h 34.2% vs 41.1%)
  → no case for replacing the live model on false-alarm grounds; a model fitted on Nov 12 + Nov 20 counts would have the most data

## Injection eval, Nov 20 (cmd/inject, fit-set model, fallback 90; data/ml/injection-2026-11-20.csv)
- 1,340 held-out ships, 322 with a usable switch-off time → 1,610 injections; every watch censored by a feed outage (0 full 6 h)
- Controls: 6,410 real gaps on 327 held-out ships, 436.6 ship-hours (3.6× Nov 12) → "0 alarms" bounds < 0.69/100 h
- (n|r) = informing injections | still at risk at that minute

| rule | alarms | per 100 h | ≤ 30 min | ≤ 1 h | median |
|---|---|---|---|---|---|
| model α=0.05  | 87 | 19.93 | 40.3% (822\|424) | 51.4% (645\|179) | 51 min |
| model α=0.01  | 22 | 5.04  | 28.4% (761\|511) | 41.1% (536\|212) | not reached |
| model α=0.001 | 6  | 1.37  | 11.1% (736\|661) | 30.7% (452\|253) | not reached |
| naive ≥ 15    | 210 | 48.10 | 100% (1091) | 100% | 12 min |
| naive ≥ 30    | 28 | 6.41  | 100% (830) | 100% | 27 min |
| naive ≥ 60    | 3  | 0.69  | 2.4% (749) | 100% (439\|79) | 58 min |
| naive ≥ 90    | 0  | 0     | 0.6% (741) | 1.1% (378\|369) | 87 min (58 at risk) |
| naive ≥ 120   | 0  | 0     | 0% | 0% | not reached |
| fallback 90 alone | 0 | 0 | 0.3% (738) | 0.3% (373\|370) | not reached |
| α=0.01 + fallback 90 | 22 | 5.04 | 28.6% (764) | 41.3% (539\|212) | 84 min (51 at risk) |
| α=0.001 + fallback 90 | 6 | 1.37 | 11.4% (739) | 30.9% (455\|253) | 87 min (47 at risk) |
- ≤ 2 h: n/a for every model/combined rule (longest watch 113 min)
- Matched false alarms: α=0.01 (5.0/100 h) vs naive ≥ 30 (6.4): 41% vs 100% within 1 h; α=0.001 (1.4) vs naive ≥ 60 (0.7): 31% vs 100%
  → as on Nov 12, at equal measured false alarms the naive timer detects more on this data
- Fallback adds no control alarms (no control gap reached 90 live min: the cost of any ≥ 90-min rule is unmeasured here, only < 0.69/100 h)
- Injections watched past 90 min (n=71, 53 ships, all in the 04:42–06:34 stretch), detected by 90 min:
  model α=0.01 31 (44%) → + fallback 59 (83%); α=0.001 24 → 54; naive ≥ 90 71 (100%)
- By reception at T (≤ 1 h, model α=0.01 → α=0.01 + fallback): poor < 8.2% 16.8% (n=81) → 16.8%; median 51.0% (143) → 51.0%;
  good ≥ 16.2% 74.7% (191) → 74.7%; cell < 30 min data 19.5% (121) → 20.2% (124). Fallback only shows after 90 min, past most watches
- Stratified α=0.001 ≤ 1 h: poor 9.6% (77), median 41.7% (123), good 58.3% (138), unknown 11.1% (114)

## Live alerts vs DMA, Nov 20 (cmd/alertcheck, data/alerts/2026-11-20T*.jsonl, -feed restricts to feed-alive minutes)
- 80 silence events → 35 episodes (ship + last-heard fix) on 32 ships; all from the model (logs predate the fallback)
- feed miss (DMA heard the ship while our feed was alive and silent): 32 episodes / 29 ships, 7 reached alert
- silent to both: 0; DMA one-sided: 0
- no DMA: 3 episodes / 3 ships, all reached alert, all unnamed: 234851788 (54.45 N 12.00 E, Fehmarn Belt),
  214487344 (57.71 N 11.10 E) and 217808350 (57.66 N 11.83 E) — Swedish west coast, outside DMA's view
- Every judgeable live alert on Nov 20 was a false alarm. Most windows 15–40 min, ships at 6–13 kn in mid-strait; typical DMA fixes in nearly every gap minute
- Weakest "miss": ELISE (Kiel Fjord) — DMA fixes in 1 minute of 42; DMA's own reception there is sparse
- Several windows end at a "cleared" after the laptop slept (06:54, 20:53): DMA fixes during our outage are excluded but listed
- Implication: these were feed throttling, not dark ships. Possible causes (untested): the live model's per-cell hearing is
  ~25% above Nov 20 levels (stability check), and feed silences are correlated across ships (several open within minutes, e.g. 05:07–05:12)

## Empirical gap model (internal/gapmodel, cmd/gapmodel) — does it beat the naive timer? No.
Idea: feed silences are bursty, so learn how long confirmed feed misses last instead of multiplying per-minute hearing chances.
- Training gaps: fit-set ships (FNV split); a gap starts at a feed fix ≥ 1 kn where DMA shows the ship present & moving.
  Length = live minutes exactly as detect.LiveMinutes (feed alive + projected position in the feed area, capped at 6 h).
  Ends (event) at the next feed fix; right-censored at a feed outage (> MaxFeedDownMin), end of data, the 6 h cap, or when DMA
  stops showing the ship present & moving (censoring rather than dropping avoids biasing toward short gaps).
- S_g(t) = P(silent ≥ t live minutes), Kaplan–Meier per group; groups = reception tier at the last fix (terciles of fit-set
  reception-model hearing chance over training gaps; < 30 ship-min = unknown) × own reporting rate (median of last ≤ 5 feed gaps
  not spanning an outage: < 3 / 3–6 / 6–12 / ≥ 12 min / none). 20 groups.
- Shrinkage, per minute on the hazard: h_g(t) = (d_g(t) + k·h_pool(t)) / (n_g(t) + k), k = 20 "pseudo-ships at risk".
  Where a group has many gaps still at risk its own hazard dominates; in its tail or when small it follows the pooled hazard;
  an empty group equals the pooled curve. Pooled-only curve = the naive timer inside the same framework (moving ships, live minutes).
- Score p = S_g(t) at the current silent live minutes; flag if p < α. Same "moving at last fix" and outage rules as ScoreGap.
- Sanity: refactoring cmd/inject onto internal/evalday reproduced the Nov 20 numbers above exactly.
- Fixed a pre-existing cmd/inject bug: a switch-off minute could start before the ship's first feed fix, giving an empty
  "last fix" (speed 0, year 1). Candidates now start at the first minute beginning at/after the first fix (1,091 → 1,099 naive n).
  Watches also no longer stop when every rule has fired, so control ship-hours don't depend on the rule set (still 436.6 h).

### Diagnostics (cmd/gapmodel; plain KM quantiles in live minutes; — = not reached because of censoring)
- Nov 12 (99 feed min): 2,287 gaps on 176 ships, 289 censored (103 outage, 115 end of data, 71 DMA lost/stopped). Pooled p50/p90/p99 = 4/11/80;
  longest gap 79 → the pooled curve hits 0 at 80: every α ≤ 0.01 just means "longer than any gap seen" (tail not estimable).
  Tiers: poor 4/13/—, medium 4/10/27, good 3/8/16, unknown 4/12/80. Rates: <3 4/11/39, 3–6 4/10/30, 6–12 4/12/—, ≥12 6/15/— (n=32), none 5/23/80.
  Log-rank (optimistic: gaps of a ship aren't independent): tiers χ²=54.7 (df 3), rates 24.1 (df 4), all groups 100.3 (df 18).
- Nov 20 (314 feed min): 7,479 gaps on 359 ships, 956 censored (685 outage, 271 DMA). Pooled 4/12/60, longest 104 (censored → pooled never < 0.5%).
  Tiers: poor 4/15/—, medium 4/11/23, good 3/9/19, unknown 4/14/—. Rates: <3 4/10/25, 3–6 4/12/50, 6–12 4/13/60, ≥12 5/21/— (n=85), none 4/18/—.
  Log-rank: tiers χ²=199, rates 54.5, all 242.
- So groups do differ, mostly by reception tier (p90 9 vs 15 min); rate adds little within a tier. But they differ in the body
  (p50–p90), and the decision needs the 1–2% tail, which rests on a handful of gaps per group.
- Silence needed to flag at α=0.02 (Nov 20): pooled 28; good tier 16–24; medium 20–32; poor 32–never; unknown 32–41.
  At α=0.01 most poor/unknown groups never flag; at α ≤ 0.005 almost nothing does.

### Setup (a), headline: fit on Nov 12 (fit-set ships), test on Nov 20 held-out ships
1,610 injections on 322 ships; controls 6,410 real feed-miss silences on 327 ships, 436.6 ship-hours; longest watch 113 min (≤ 2 h n/a).
| rule | alarms/100 h | ≤ 30 min (n) | ≤ 1 h (n) | median |
|---|---|---|---|---|
| naive ≥ 15 | 48.10 | 100% (1099) | 100% (1099) | 12 |
| naive ≥ 20 | 21.07 | 100% (1009) | 100% (1009) | 17 |
| naive ≥ 30 | 6.41 | 100% (840) | 100% (840) | 27 |
| naive ≥ 45 | 2.98 | 9.7% (774) | 100% (638) | 42 |
| naive ≥ 60 | 0.69 | 2.4% (756) | 100% (436) | 57 |
| naive ≥ 90 | 0 | 0.6% (748) | 1.1% (372) | 87 |
| reception α=0.05 (Nov 12 fit-set) | 8.02 | 20.9% (788) | 27.3% (507) | — |
| reception α=0.01 | 2.98 | 10.6% (755) | 17.4% (428) | — |
| reception α=0.001 | 0.69 | 2.2% (742) | 10.0% (385) | — |
| gap grouped α=0.05 | 37.79 | 90.3% (955) | 90.3% (933) | 14 |
| gap grouped α=0.02 | 9.16 | 72.4% (810) | 87.8% (736) | 27 |
| gap grouped α=0.01 | 1.15 | 11.4% (758) | 35.4% (492) | 75 |
| gap grouped α=0.005 / 0.001 | 0 | 0.5% (748) | 2.8% (374) | 79 |
| gap pooled α=0.05 | 34.59 | 88.7% (975) | 88.7% (953) | 14 |
| gap pooled α=0.02 | 8.47 | 89.0% (810) | 89.0% (777) | 25 |
| gap pooled α ≤ 0.01 | 0 | 0.5% (748) | 2.8% (374) | 79 |
- Matched false alarms (closest naive / reception): grouped α=0.05 (37.8/100 h, 90% ≤ 30) vs naive ≥ 15 (48.1, 100%) — but naive ≥ 20
  has fewer alarms (21.1) and still 100%; grouped α=0.02 (9.2, 88% ≤ 1 h) vs naive ≥ 30 (6.4, 100%) / reception α=0.05 (8.0, 27%);
  grouped α=0.01 (1.15, 35% ≤ 1 h, median 75) vs naive ≥ 60 (0.69, 100%, median 57) / reception α=0.001 (0.69, 10%);
  grouped α ≤ 0.005 (0 alarms, median 79) vs naive ≥ 90 (0, median 87).
- At every grouped α there is a naive N with fewer or equal false alarms and higher detection. Grouped also loses to pooled at
  α=0.02 (9.2 vs 8.5 alarms, 72% vs 89% ≤ 30 min). It does beat the old reception model at matched alarms everywhere
  (e.g. 9.2/100 h → 88% ≤ 1 h vs reception α=0.05 8.0/100 h → 27%).
- By tier (α=0.01, ≤ 1 h): good 76.5% (n=92) vs reception 41.5%; unknown cells 37.6% (270) vs 7.7%; poor 9.5% vs 2.0%.
- Real feed-miss silences flagged (of 6,410 on 327 ships): grouped α=0.05 165 (118 ships), 0.02 40 (38), 0.01 5 (5), ≤ 0.005 0;
  pooled 151 / 37 / 0; naive ≥ 30 28 (28 ships), ≥ 60 3, ≥ 90 0; reception α=0.01 13 (9 ships).

### Setup (b): fit on Nov 20 fit-set ships, test on Nov 20 held-out ships
- grouped α=0.05 33.4/100 h, 90.5% ≤ 30; α=0.02 10.5, 48.6% ≤ 30 / 71.4% ≤ 1 h; α=0.01 2.3, 28.2% ≤ 1 h; α=0.005 0, 12.2% ≤ 1 h; α=0.001 never fires
- pooled α=0.05 34.6, 88.7%; α=0.02 7.3, 88.5% (median 26); α=0.01 0.69, 87.3% ≤ 1 h (median 58) = naive ≥ 60 (0.69, 100%, 57); α ≤ 0.005 never
- Same verdict: naive ≥ 30 (6.4, 100%) beats grouped α=0.02 (10.5, 71%); naive ≥ 45 (3.0, 100% ≤ 1 h) beats grouped α=0.01 (2.3, 28%).
  Grouped is worse than pooled even same-day (α=0.01: 2.3 alarms and 28% vs 0.69 and 87%).
- Shrinkage sensitivity (k = 100, 500): grouped converges to pooled (e.g. (a) k=100 α=0.02: 7.8/100 h, 90.6% ≤ 1 h, median 25;
  (b) k=500 α=0.01: 0.9/100 h, 63% ≤ 1 h). No strength beats naive at matched alarms.

### Verdict
- Setup (a): NO. The grouped empirical model does not beat the naive timer at matched false alarms. At its best point
  (α=0.02: 9.2 alarms/100 h, 88% detected ≤ 1 h, median 27 min) naive ≥ 30 min has 30% fewer alarms (6.4) and detects 100% by 30 min
  with the same median (27). Grouping by reception tier / reporting rate also doesn't beat its own pooled curve.
- Why: (1) on synthetic switch-offs every silence lasts forever, so any monotone silence threshold detects 100% at its threshold;
  a model can only win by cutting false alarms, i.e. by knowing which ships' long feed silences are normal. Groups differ in the
  body of the gap distribution but the 1–2% tail that sets the threshold rests on tens of gaps per group and doesn't transfer
  (Nov 12 tail ends at 79 min). (2) ~11% of injections have a slow last feed fix (< 1 kn, though DMA had ≥ 3 kn at T): the
  model (like the reception model) never judges those; naive ignores speed. (3) Controls: 436.6 h can't separate rates < 0.7/100 h.
- The empirical approach is a large improvement over the per-minute reception model (which is miscalibrated: bursty gaps), but
  in practice it collapses to "flag after ~25–30 live minutes" — a naive timer in live minutes for moving ships.
- Not wired into the server. Worth trying only with much more fit data (several days) to estimate group tails, or with a feature
  that predicts long feed silences better than cell/rate (e.g. simultaneous silence of nearby ships = throttling burst).

## Decision: live detector switched to a timer (server -detector=timer, default)
- Timer mode: a ship moving ≥ 1 kn at its last fix → watch after 60, alert after 120 live minutes of silence (-watch-min / -alert-min).
  Live minutes as the fallback counts them: feed alive, projected position still inside the feed area, capped at 6 h;
  silences spanning > 5 min of feed outage aren't judged. Reason "timer". The reception model + fallback stay available (-detector=model).
- Why:
  - Nov 20 injection (held-out ships, 436.6 control ship-hours): at matched false alarms the naive timer beat the reception model
    (α=0.01: 5.0/100 h, 41% ≤ 1 h vs naive ≥ 30: 6.4/100 h, 100%) and the empirical gap model (grouped and pooled) on both setups.
  - Live: all 32 judgeable Nov 20 alerts from the reception model were feed misses (DMA heard the ship throughout).
  - Thresholds: naive ≥ 60 had 0.69 false alarms/100 h (3 of 6,410 real feed-miss silences) and caught 100% within 1 h;
    ≥ 90 and ≥ 120 had 0 alarms (< 0.69/100 h, the controls can't resolve lower). 60 = watch, 120 = alert keeps alerts for silences
    no confirmed feed miss in our data has reached (longest live gaps seen: 79 min Nov 12, 104 min Nov 20).
  - The live timer is closest to "gap pooled α=0.01" fitted on Nov 20 (flags at 60 live min): 0.69/100 h, 87% ≤ 1 h — the 13% shortfall vs
    the wall-clock naive rule is ships whose last feed fix was < 1 kn, which the timer doesn't judge (by design: moored/anchored ships).
  - Expected watch rate from feed misses alone: ~0.7 per 100 moving ship-hours ≈ 1 per hour at ~130 judged ships (rough; Nov 20 only).
- Coverage tier on every alert/event (`tier`: good / medium / poor / unknown), from the reception model's cell of the last fix.
  Cut points = terciles of cell hearing chance weighted by heard feed fixes (as cmd/gapmodel's terciles over gaps, which start at fixes);
  cells < 30 ship-min = unknown. Live model (data/grid/reception-res6.csv): ≈ 12% / 16% (gapmodel Nov 12 fit-set: 13.9% / 19.5%).
  Weighting by ship-minutes present instead would give 0.9% / 7.6% — not comparable. Timer mode runs without the model (tier unknown).
- Alerts are sorted: alert before watch, then tier good → medium → poor → unknown (silence in good coverage is the most surprising),
  then longest silence. Web: Dark list and ship panel show reason and coverage tier; "chance" only for reception-model alerts.
