## Subagents now count toward your usage

- **Subagent tokens and costs are included.** Claude Code logs the work of
  the subagents a session runs in separate files, which claumon never read.
  They now add to their parent session, Today, History and the hourly
  heatmap, each priced at the subagent's own model. On my data this added
  about 13% to the cost. Thanks to @Evanok for finding and fixing it (#16).

- **What you'll see after updating:** token and cost numbers go up if you
  use subagents. Past days are recomputed at startup, as long as their
  transcripts still exist. Rate-limit gauges and forecasts don't change:
  they come from Anthropic's usage API.

- **Sessions that switch models are priced correctly.** The whole session
  was priced at the last model it used, so its cost could disagree with the
  daily totals. Each response is now priced at its own model.

- **Opus 5.6 and Sonnet 5.6 pricing.** They cost the same as the 5.5 models:
  $4/$20 per MTok with cache reads at $0.20 for Opus, $2/$10 with cache
  reads at $0.10 for Sonnet. Before, Opus 5.6 was priced at the higher
  Opus 5 rates and Sonnet 5.6 cache reads at twice their price. Running
  installs may already have the new prices from the daily price refresh.

- **Session details open again** for sessions with a reply that has no
  output tokens. They showed "Failed to load session".

## Security fix

- **File names can no longer run code in the dashboard.** Some file names
  and memory fields were put into the page without escaping. A cloned
  project with a specially crafted file name in `.claude/rules/` could have
  run a script in the dashboard, which can read your sessions and memory
  files, stop sessions and move memory files to the trash. I found this
  while reviewing the code and don't know of anyone using it. Updating is
  recommended.

- **Links to files with quotes in their names work** in Memory Health and
  the memory graph.

## Memory health

- **Spanish memories are scored fairly.** Specificity only recognized
  English wording, so memories written in Spanish scored low and got "not
  clear what to do" suggestions. Thanks to @ezeed (#3).
