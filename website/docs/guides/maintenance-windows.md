---
title: Maintenance windows
description: Restrict patching to the times you allow.
---
Restrict patching to specific time windows and exclude certain dates:

```yaml
spec:
  maintenance:
    timeZone: Europe/Copenhagen  # IANA zone name, DST-aware (default: UTC)
    excludeDates:             # holidays, blackout periods (YYYY-MM-DD)
      - "2026-12-24"
      - "2026-12-25"
      - "2026-12-31"

    windows:                  # when patching is allowed (in timeZone)
      - days: ["Monday", "Friday"]
        startTime: "01:00"
        endTime: "05:00"

      - days: ["Wed"]
        startTime: "22:00"
        endTime: "02:00"      # spans midnight

      - startTime: "03:00"    # every day
        endTime: "04:00"
```

- Times and dates are evaluated in `timeZone`, an IANA name such as `Europe/Copenhagen` or `America/New_York`. Omit it for UTC. An unknown zone blocks patching and is reported in the status message.
- Daylight saving is followed automatically. A start or end time that does not exist on the spring-forward day (e.g. `02:30` when clocks jump from 02:00 to 03:00) is shifted forward by the gap; on the fall-back day a window covering the repeated hour stays open through both occurrences.
- Day names accept full names or 3-letter abbreviations, case-insensitive.
- Omit `days` or use `["Any"]` to match every day.
- Windows may span midnight.
- Patching pauses outside the windows and on excluded dates.
