# Singularity: a site handed whole to an agent

The operator writes a goal for a site, switches it on and walks away. From
then on an agent manages that site entirely by itself: what to change,
when, why, what to look at afterwards and when to look again are its
decisions, and so is the moment the goal is met. It may take hours, days
or months. Nothing is asked of the operator on the way; they hear from it
once, when it says how it ended.

It is the site page's **Singularity** tab, `middleware singularity …`
([cli.md](cli.md)) and `/sites/{domain}/singularity`
([api.md](api.md#singularity)); the code is `internal/singularity`.

## What the house does not decide

The first design had the house run the loop: a hypothesis written down
before every change, a test copy, a canary, a measuring window and an
automatic rollback. It was refused: a house that decides how the agent
works is a house that manages the site, and the point is that nobody
does. So none of that is imposed. The agent is told about its tools as a
**menu**, to use as it sees fit:

| What | How |
|---|---|
| Everything a conversation of the site has | its folder, `site show`, logs, events, tasks, database copies and restores, browsers, restart, deploy, `exec` |
| The site's numbers | `site visits`, `site webvitals`, `site uptime`, `site network` |
| Test copies | `site staging <domain> create`, and on a copy `promote` and `refresh`; `undo` on the site |
| Canary | `site canary <domain> [promote \| rollback]`, when the manifest's `run.canary` asks for one |
| Its own mission | `singularity status`, `singularity journal`, `singularity done`, `singularity give-up` |

Whether to try a change on a copy first, give it to a few visitors first,
or edit the site as it serves is its to judge, as is how to measure
anything. What the house does not count (a sign-up, a sale, a position in
a search engine) it measures itself, building what it takes inside the
site.

## What the house does hold

- **The walls are the site's own.** Its sessions are conversations of the
  site (`<domain>#<hex>`, origin `singularity`): the same jail (the site's
  folder and HOME), the same socket scopes, plus the menu above. It
  reaches no other site and nothing of the house. Its test copies are the
  exception, and only its own: the copies the site had when it was
  switched on, and the ones it made since (`mission.copies`). A copy says
  whose it is in its own manifest, so "every site that calls itself a
  copy of this one" would let any site walk into its hands.
- **The switch is the operator's**, kept in `data/singularity/<domain>/`,
  where no site's turn reaches, and not in the manifest: a site's agent
  writes its manifest, and a switch there would let any conversation of a
  site give itself the run of it. **Stop** cuts its turn and writes the
  switch off, so a restart does not bring it back.
- **The subscription is shared** with the operator's own work: above
  `quota_percent` of a window (80 by default) no turn starts until it
  resets. No dollar caps.
- **A journal it cannot write**, `journal.jsonl`: every wake, every turn
  with the commands it ran and the files it edited, every call it made to
  the house and every refusal. It is asked to justify nothing beforehand;
  the journal is for the day the operator wants to know why.
- **One agent per site.** While a mission is on, the network's agent is
  refused every route of the site and the automatic repairs leave it
  alone; an error on the site wakes its own agent early instead (not
  sooner than `min_minutes` after its last wake).

## How it works

`data/singularity/<domain>/`:

| File | What it holds |
|---|---|
| `mission.json` | the goal, the switch, agent and model, wake bounds, quota share, its copies, and how it ended (`status`, `report`, `ended`) |
| `state.json` | its session, its running turn, its next wake, why it was held back |
| `journal.jsonl` | the journal |

- **Wakes**: as the crew's ([crew.md](crew.md)). Every turn ends with
  `Summary:` and `Next:` lines and the house wakes it then, between
  `min_minutes` (10) and `max_minutes` (a week by default, up to thirty
  days); `Next: 3d` is a valid answer.
- **Memory**: every wake is a new conversation. What it needs from the
  ones before it wrote in its notebook,
  `data/homes/<domain>/singularity/notebook.md`, which the tab shows. The
  last 30 sessions are kept, listed among the site's conversations.
- **The end**: from its own running session only,
  `middleware singularity done <domain> -` or `… give-up <domain> -`, with
  a report on stdin: what it understood the goal to be, what it did, how
  it knows, how it leaves the site. That is pushed to every device of the
  operator's (`singularity.done`, `singularity.gave_up`) and leads the
  tab. The operator cannot sign it for the agent: whoever wants a mission
  over switches it off.
- **After the end** it stays on and is woken to keep the site healthy and
  repair what breaks, changing nothing else. A new goal clears the ending
  and sets it to work again.

What the site says to the world is said in the operator's name, and the
site's jail does not cover that. Its sessions are told to keep it lawful
and honest (no deceiving visitors, no faked engagement, no spam), not to
spend money or open accounts in the operator's name, and never to get
round a check meant for a person. Those are words, not walls: an operator
who hands a site over accepts what the agent publishes on it.
