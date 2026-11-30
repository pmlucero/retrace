### retrace check: swap\-model \(claude\-haiku\-4\-5\), repeat 3, 3 sessions

| session | replays | diverged at |
|---|---|---|
| short | 1 identical |  |
| checkout\-split | 3 diverged | step 3 tool\_use search\_orders \(2\)\, step 5 tool\_use markup \(1\) |
| invoice\-lookup | 3 diverged | step 1 tool\_use get\_invoice \(2\)\, step 2 tool\_use lookup \(1\) |

- checkout\-split, step 5 tool\_use markup: \$\.a\: \"\<b\>\[x\]\(http\:\/\/e\.example\)\|\<\/b\>\" → \"2\"
- invoice\-lookup, step 1 tool\_use get\_invoice: \$\.text\: …xxxxxxxxxxxxxxxxxxxxAyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy… → …xxxxxxxxxxxxxxxxxxxxByyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy…
- invoice\-lookup, step 2 tool\_use lookup: \$\.year\: 2025 → 2026

- **sessions:** 2 diverged\, 1 identical
- **replays:** 6 diverged\, 1 identical
- **diverged at:** get\_invoice tool\_use \(1 session\)\, lookup tool\_use \(1 session\)\, markup tool\_use \(1 session\)\, search\_orders tool\_use \(1 session\)
- **cost (est.):** \$0\.00

