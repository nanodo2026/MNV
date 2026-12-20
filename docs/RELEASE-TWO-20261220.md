# Nanodo Release Two — 2026-12-20 update

This update builds on the 2026-12-14 Release Two note
(`RELEASE-TWO-20261214.md`). Everything in that note still applies; this
note covers builds -22 to -25 and the MNV watch-mode division of labour
settled on 2026-12-20.

Current build:

- Binary: `nd-v26bx-muse` Release Two **-25**
- MD5: `2d49934778e4132bfb96ffbd366c826b`
- Build -24 MD5: `6bce4c22f98807790f8c41a8f93ebbcc` (whitelist fix)
- Installs on the board as `/usr/bin/nd-v26bx-muse`, same as before. The
  Release One binary `/usr/bin/nd-v26bx` is still untouched.

## Builds -22 to -25

- **-22** — memory floor 8192 kB: local compute tasks abort before
  capture when free memory is below the floor, instead of dying
  mid-task.
- **-23** — ON DUTY: a board with an assigned job is ON DUTY. The web
  page shows the ON DUTY badge and blocks Connect while on duty; only
  Muse toggles duty (`duty.set` over the device link). The badge is
  read-only on the page, and page lamps change only on board
  confirmation. Scheduled jobs check duty first: duty off = silent log
  only; duty on + board offline = at most one failure email per
  episode.
- **-24** — whitelist fix.
- **-25** — duty is Muse-only: the firmware rejects MQTT `set_duty`;
  duty changes only through Muse's device link.

## MNV watch modes: board CPU vs backend (frank, 2026-12-20)

One job at a time: the user tells their Muse what to watch, Muse loads
that program on duty. Detection is image-change based, per mode.

**Board CPU does detection + trigger (no backend judgment needed) —
four things:**

1. **Motion detection** — the simplest; board-side, as before.
2. **Gauge** — on duty the nanodo itself observes the gauge on-board,
   continuously. When the reading reaches the red zone / the user's
   set maximum, the board triggers capture + push. Muse then studies
   the frame, confirms, and alarms. A gauge alarm is never
   motion-triggered and never Muse polling.
3. **Faucet leak** — board-side image-change detection at the spout;
   trigger on drip/stream onset.
4. **Stove fire** — board-side image-change detection; trigger on
   flame onset.

**Backend (Muse video analysis) judges — three things:**

5. **Counting people** — board records, Muse counts entries and times
   from the video (large clips via Google Drive).
6. **Who entered** — Muse identifies who came through the door from
   the studied frames (a known person only when the user has given
   that context; otherwise a stranger is reported as a stranger).
7. **Squirrel** — Muse finds and cuts the squirrel segments from a
   recording.

Alarm rule (unchanged): an alarm is serious. Board-side modes trigger
on their own condition; Muse confirms from studied frames before any
alarm email. Alarm email: conclusion first, keyframe + clip attached
(Drive link if oversized). Manual recordings never alarm.

## MNV Test Bench round 1 — findings (2026-12-20, bench v2)

Test setup: MNV Test Bench v2 auto-loop on the MSI screen, nanodo
camera pointed at it, board on duty with motion armed. Six scenes,
event delay 15 s. Round 1 evidence (clips studied frame by frame):

- **Scene 1 gauge** — captured. Needle rose 21.0 °C → crossed the
  28.0 °C threshold → 31.4 °C at clip end, still climbing toward the
  red zone. Chain proven: trigger → clip → Muse reads the value from
  frames.
- **Scene 2 faucet** — opening captured (normal faucet, no drip).
  The drip onset window produced no motion clip: generic motion
  triggering missed this slow change.
- **Scene 3 stove** — opening captured (stove graphic, NORMAL). The
  flame onset window likewise produced no motion clip.
- **Scene 4 door** — captured. A woman entered (white coat, grey
  scarf, phone + coffee cup); Muse's backend judgment: a lady
  entered, matching the bench ground truth.

Finding: generic motion triggering catches scene switches and fast
motion, but misses slow onsets (drip, flame). This validates the
division above — gauge, faucet and stove must run as board-side
per-mode image-change programs on duty, not as generic motion alarms.
Scenes 5 (counting) and 6 (squirrel) are backend-judged from recorded
video per the division.

## Known limits

- Unchanged from the 2026-12-14 note, plus: board-side faucet/stove
  per-mode detectors are the next build step; tonight's bench ran on
  generic motion triggering, which is why scenes 2 and 3 onsets were
  missed.
- Stored clip frames are upside down (sensor mounting), as before;
  rotate 180° for viewing. Snapshot JPEGs are already upright.

## Install

Same as before — copy the -25 binary to the board as
`/usr/bin/nd-v26bx-muse`, restart the nanodo service, re-arm motion
detection, and set duty through Muse. Restart resets motion to
disarmed, as before.

---
Release note v20261220 · Nanodo Release Two (-25) · supersedes the
-22…-25 gap in `RELEASE-TWO-20261214.md`
