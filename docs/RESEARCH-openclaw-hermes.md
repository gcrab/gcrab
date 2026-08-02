# OpenClaw and Hermes Agent Deep Research Report

> Saved from Clay's claude.ai research session, 2026-08-02. Feeds the gclaw product thesis:
> smaller kernel, hard budget controls, replay/debug tooling, clear trust boundaries, Hermes-grade setup UX.

## Executive summary

OpenClaw and Hermes Agent occupy the same broad category—open-source, self-hosted, tool-using agents that can live in a terminal, browser, or messaging surface—but they optimize for noticeably different design centers. OpenClaw is built as a gateway-first, highly extensible personal-assistant platform with a typed plugin/capability model, a WebSocket control plane, strong OpenTelemetry support, and unusually broad surface area across channels, providers, mobile/desktop nodes, and multi-agent routing. Hermes Agent is built as a productized, Python-centric agent shell with a large built-in tool and platform inventory, persistent memory, profiles, gateway/chat surfaces, a dashboard, cron, MCP, and a strong emphasis on "works out of the box" UX and learning-oriented features such as skill creation and memory workflows. Both are MIT-licensed and both are very actively developed.

My bottom-line assessment is that OpenClaw is the stronger *platform architecture* and Hermes is the stronger *product experience*. OpenClaw's documented boundaries, typed plugin SDK subpaths, capability registry, and first-class observability constitute a cleaner "systems" story for a future ecosystem. Hermes, by contrast, currently offers the smoother day-one experience: setup, migration, dashboarding, session analytics, prompt caching across sessions, and a large set of built-in tools and integrations are all easier to get to value with. That split is also visible in community sentiment: OpenClaw users repeatedly praise breadth and power but complain about setup overhead, fragility, security posture, and local-model slowness; Hermes users repeatedly praise memory, out-of-box usability, and long-running-task behavior but complain about token burn, abstraction-heavy debugging, and a growing monolithic core.

The strongest evidence that there is still room to build a better agent is that neither project cleanly dominates on the metrics that actually matter in practice: harness efficiency, local-model usability, operator safety, debugging clarity, and controlled complexity. Public benchmark material shows that more minimal harnesses can outperform feature-heavy ones in some settings, and WildClawBench's harness comparison shows that the best harness varies by model rather than by a single universally superior scaffold. Meanwhile, both communities continue to surface recurring complaints about reliability, cost, context growth, and awkward failure modes. That leaves a large opening for a "narrow-waist" agent: modular like OpenClaw, usable like Hermes, materially leaner than both.

If I were forced to summarize in one sentence: **OpenClaw is the better substrate for an extensible agent platform; Hermes is the better packaged agent product today; neither is yet the obvious "final form" for a secure, efficient, general-purpose personal agent.**

## Project anatomy and codebase structure

OpenClaw's official repository and documentation position it as a self-hosted gateway that connects chat apps and devices to AI agents, with the gateway acting as the control plane rather than the entire product. The repo's development workflow is explicitly TypeScript/Node-based (`pnpm install`, `pnpm gateway:watch`, `tsx` for direct TypeScript execution), and the monorepo exposes folders such as `apps`, `config`, `deploy`, `docs`, `extensions`, and `packages`, with more than 73,000 commits visible on the main GitHub page. The docs describe an integrated runtime in which each configured agent gets its own workspace, bootstrap files, and SQLite-backed session store, while plugin authors are pushed toward documented SDK entrypoints rather than internal imports.

Hermes Agent's official repository and docs position it as a self-improving, multi-surface agent that runs in CLI, TUI, desktop, gateway/chat platforms, API server, ACP adapters, and as a Python library. Its architecture page is unusually candid about code structure: `run_agent.py`, `cli.py`, `hermes_cli/main.py`, `setup.py`, `tools/mcp_tool.py`, and `gateway/run.py` are all labeled "large file," while the platform-agnostic core centers on one `AIAgent` class reused across entry points. The repo shows more than 19,000 commits, and the documentation emphasizes registry-driven optional subsystems—MCP, plugins, memory providers, cron, RL environments, and multiple platform adapters.

Those differences are easier to see in architecture form:

```mermaid
flowchart LR
    subgraph O["OpenClaw"]
        O1["Channels / mobile nodes / apps / web UI"]
        O2["Gateway WebSocket control plane"]
        O3["Embedded agent runtime"]
        O4["Typed capability/plugin SDK"]
        O5["SQLite sessions + workspace files + OTEL diagnostics"]
        O1 --> O2 --> O3 --> O4
        O3 --> O5
    end

    subgraph H["Hermes Agent"]
        H1["CLI / TUI / desktop / gateway / API / ACP"]
        H2["AIAgent core"]
        H3["Tool registry + 70+ tools / 28 toolsets"]
        H4["Plugins / MCP / memory providers / cron"]
        H5["SQLite + FTS5 sessions + dashboard + insights"]
        H1 --> H2 --> H3
        H2 --> H4
        H2 --> H5
    end
```

The OpenClaw side is more "distributed systems" in flavor: long-lived gateway, explicit node/control-plane protocol, channel plugins, provider plugins, agent harness plugins, capability registrations, and strong separation between core and plugin surfaces. Its plugin internals page documents a pre-runtime safety gate that rejects plugins whose entries escape the plugin root, are world-writable, or have ownership mismatches, and it explicitly states that plugins should not import `src/**` internals. It also includes a native diagnostics-to-OpenTelemetry path with traces, metrics, and logs over OTLP/HTTP.

The Hermes side is more "single product with many surfaces." The same agent core services terminal, dashboard, gateway, cron, ACP, and API modes; tools self-register at import time into a central registry; sessions are persisted in SQLite with FTS5; and the gateway unifies more than 20 messaging adapters. Hermes also has a richer built-in memory/productivity story than OpenClaw in the default install: bounded `MEMORY.md` and `USER.md`, optional external memory providers, slash commands, insights, dashboard configuration, and a setup wizard that promotes one-command onboarding.

From a code-quality standpoint, I would rate OpenClaw's *architectural modularity* higher and Hermes's *product cohesion* higher. That is an inference, not a repo-stated fact: OpenClaw's docs foreground boundaries, typed SDK seams, and capability-level registration; Hermes's docs foreground a powerful unified agent with multiple large core files and lots of behavior concentrated into central orchestration modules. In plain engineering terms, OpenClaw looks like a more future-proof substrate, while Hermes looks like a more aggressively integrated application.

## Attribute-by-attribute comparison

The table below is an analyst assessment based on official docs, repos, release notes, issues, and community evidence.

| Attribute | OpenClaw | Hermes Agent | Assessment |
|---|---|---|---|
| Code quality | Large, fast-moving monorepo with strong formal boundaries between core and plugins; TypeScript dev workflow; extensive CI/testing docs. | Large Python codebase with explicit "large file" hotspots in core agent, CLI, setup, MCP, and gateway layers; still backed by extensive tests and release engineering. | **Edge: OpenClaw** for maintainability architecture; **Hermes** still credible but more monolithic in core. |
| Modularity | Typed plugin SDK with narrow subpaths, capability registrations, harness/provider/channel plugins, and explicit anti-internal-import guidance. | Registry-driven optional subsystems, but one `AIAgent` core fans into many surfaces; tool discovery is elegant, yet central orchestration is heavier. | **Clear edge: OpenClaw**. |
| Extensibility | Native capability model spans providers, speech, transcription, voice, media understanding, transcripts, image/music generation, channels, hooks, harnesses, and more. | Plugins, MCP, memory-provider plugins, context-engine plugins, dashboard extensions, and 70+ built-in tools across ~28 toolsets. | **Slight edge: OpenClaw** for native extension surface; **Hermes** is also highly extensible, especially through MCP. |
| Security model | Explicitly warns it is not a hostile multi-tenant boundary; recommends separate gateway cells per trust domain; plugin path-safety gates and optional network proxy for egress control; sandbox backend has known limitations. | Defense-in-depth docs, approvals, container/network controls, SSH backend recommended because agent cannot modify its own code; but dangerous-command checks are skipped in container backends because the container becomes the security boundary. | **Tie with different caveats**: OpenClaw is more explicit and infrastructure-centric; Hermes is more operator-friendly but easier to misconfigure into a broad trust boundary. |
| Resource efficiency | Prompt caching, TTL-based pruning, heartbeat keep-warm, and a two-lane recall system whose default lane adds no latency. | Automatic cross-session prompt caching, bounded core memory files, delegation for parallel work, and persistent containers to amortize setup cost. | **Tie**: OpenClaw is more surgical; Hermes is more automated. |
| Latency | Official emphasis on prompt caching and selective recall, but community reports repeatedly complain about local-model latency and context bloat. | Official v0.19.0 release claims ~80% lower first-turn TTFT and much faster UI streaming; however public harness benchmarks do not show a universal efficiency advantage. | **Hermes wins on product-level perceived speed; OpenClaw can be cheaper/faster in some harness comparisons**. |
| Scalability | Supports multi-agent routing, multi-gateway hosting, and one isolated gateway cell per tenant trust domain. | Supports profiles, many gateways at once, and per-profile API/gateway isolation on one machine. | **Tie** for single-operator scale; **OpenClaw** has the clearer multi-tenant story. |
| Observability | Best-in-class among open agents here: structured diagnostics, OTEL traces/metrics/logs, JSONL logs, and QA smoke tests that assert trace/metric/log shape. | Strong local operator observability: dashboard, host stats, sessions, insights, logs, and visible tool callbacks; FAQ states Hermes does not collect telemetry/usage analytics from users. | **Clear edge: OpenClaw** for machine observability; **Hermes** for end-user/admin UX observability. |
| Developer UX | Onboarding has improved substantially and docs are exhaustive, but complexity remains high; release notes explicitly say they focused on making it feel more dependable. | Very strong: setup wizard, `hermes doctor`, dashboard, update with auto-rollback/self-healing, migration from OpenClaw, clearer quickstart path. | **Clear edge: Hermes**. |
| Integrations | Broad chat/gateway ecosystem and plugin-based channels/providers/devices; official docs list Discord, Google Chat, iMessage, Matrix, Teams, Signal, Slack, Telegram, WhatsApp, Zalo, and more. | Broad chat ecosystem plus MCP, AI providers, IDE/ACP adapters, API server, browser, voice, and Tool Gateway. Docs emphasize 20+ platforms from one gateway. | **Slight edge: Hermes** for immediate breadth in one install; **OpenClaw** for ecosystem/composability. |
| Documentation | Extremely deep and unusually granular; translated docs are visible in many languages; docs include CI, testing, release validation, plugin SDK, memory internals, protocol, and more. | Also excellent: strong quickstart/user guide/developer guide/reference structure, migration docs, platform-support guidance, and feature-specific operations pages. | **Tie**, with **OpenClaw** slightly stronger for systems-level internals and **Hermes** slightly stronger for operator guidance. |
| Licensing | MIT. | MIT. | **Tie**. |
| Community activity | Repo shows 3.6k issues, 2.3k PRs, 80.8k forks, and 73k+ commits; releases continue through July 2026 with large UI/onboarding overhauls and many bug fixes. | Repo shows 5k+ issues, 5k+ PRs, 42.6k forks, 222.2k stars, and 19k+ commits; recent releases cite hundreds of contributors and very large change windows. | **Edge: Hermes** on raw visible momentum; **OpenClaw** still highly active. |
| Known limitations | Multi-tenant warning, sandbox limitations, repeated sandbox/path bugs, local-model slowness complaints. | Browser and computer-use limits, profile/chat limitations on some platforms, approval/container caveats, compaction and approval-guard issues reported by users. | **Both** still have meaningful sharp edges. |

The simplest interpretation is that OpenClaw scores highest on *platform architecture, plugin strategy, and observability*, while Hermes scores highest on *operator experience, memory ergonomics, and product integration*. The deeper reason is architectural: OpenClaw has a narrower waist and a fatter ecosystem surface; Hermes has a fatter core and a smoother shell.

## Performance claims and benchmark reality

Both projects make notable performance claims, but the evidentiary quality is uneven. Hermes's latest major release claims that first-turn time-to-first-token fell by roughly 80% across platforms and that the desktop app got a "14× faster streaming markdown" overhaul. OpenClaw's own docs are more indirect: they emphasize prompt caching, TTL-based pruning, and a split memory-recall design in which the default lane adds no latency and the expensive memory lane is only invoked when recall evidence is weak. Those are plausible engineering levers, but they are not the same thing as published end-to-end benchmark wins.

Public benchmark material complicates both narratives. A research-lifecycle benchmark reported that the minimalist Mini-SWE-Agent + Claude Opus 4.7 combination outperformed Hermes Agent and Claude Code under the same model, and the authors explicitly argued that complex, feature-rich harnesses are not necessary for top performance. WildClawBench, meanwhile, shows that the "best" harness depends on the model: for GPT-5.4, Codex outscored both OpenClaw and Hermes; for GLM 5 and MiMo V2 Pro, Hermes scored highest among the four compared harnesses; and OpenClaw was faster and cheaper than Hermes on GPT-5.4 in that suite.

For OpenClaw specifically, the benchmark literature that I found is richer than for Hermes, but it is mostly about *OpenClaw-style harnesses* rather than broad personal-assistant utility. ATBench-Claw is a safety-trajectory benchmark customized for OpenClaw-like execution chains over tools, skills, sessions, and external actions. Claw-SWE-Bench shows that adapter and harness design matter enormously: with the same GLM 5.1 backbone, a minimal direct-diff adapter scored only 19.1% Pass@1 while the full adapter reached 73.4% Pass@1. That is a strong argument that OpenClaw's performance is highly coupled to surrounding harness design rather than being an inherent property of "the agent" alone.

The most useful synthesis is this:

| Claim type | OpenClaw | Hermes Agent | Rigorous reading |
|---|---|---|---|
| Official latency/cost claim | Prompt caching reduces token cost and latency; default recall lane adds no latency. | v0.19 claims ~80% lower TTFT and major UI speedups. | These are credible implementation claims, but not independent proof of superior end-to-end task efficiency. |
| Independent benchmark support | Stronger in coding/safety-harness literature around OpenClaw-style setups. | Present mainly as one harness among others in broader studies. | OpenClaw is more benchmarked; Hermes is more product-claimed. |
| Community-perceived performance | Repeated complaints about local-model slowness and context bloat. | Repeated praise for long-running tasks and out-of-box responsiveness, but complaints about token usage and hidden abstraction overhead. | Perceived speed and true cost efficiency are not the same thing. |
| Resource model | More controllable/tunable. | More automatic but sometimes heavier. | OpenClaw gives the operator more knobs; Hermes reduces manual tuning at the price of opacity. |

My conclusion is that **Hermes currently has the stronger product-level latency story, while OpenClaw has the stronger operator-level efficiency controls**. Neither has yet demonstrated a decisive, cross-model, cross-workload performance advantage that would close the case.

## Community feedback and known failure modes

The community split is remarkably consistent across GitHub issues, Reddit, HN, and public Q&A. OpenClaw gets praised as powerful, broad, and capable of real operational leverage when heavily customized; users describe it as feeling like a genuine personal-agent platform and, in some cases, report running businesses or agency workflows with it. At the same time, users repeatedly complain that it is hard to set up, often brittle after updates, slow with local models, expensive in token usage, or unclear on what its everyday "killer use case" really is. Reddit threads explicitly describe OpenClaw as "incredibly powerful" but also as something that assumes you can debug config files and maintain the system when things break.

Hermes gets praised for memory depth, long-running tasks, out-of-box reliability, and a more modern-feeling UX. Multiple Reddit comparisons say some version of "Hermes just works," especially for browsing, memory retention, and day-to-day use. But the complaints are also consistent: users say the abstraction can make debugging murky, the token consumption can be higher, and the experience can feel overhyped if the chosen model is weak or if the operator expects too much from automation without learning the system.

Public Q&A footprint is still immature for both. OpenClaw has some Stack Overflow-tagged activity, but the conversational center of gravity is clearly Reddit/GitHub/Discord rather than classic Stack Overflow. Hermes appears even more concentrated in GitHub/Discord/Reddit, with "Stack Overflow for Agents" showing niche implementation posts such as GNOME Wayland computer-use failures and Docker credential persistence questions. That matters because community knowledge is still fragmented and often anecdotal rather than codified.

### Best and worst items from each project

| Project | Best current item | Why it matters | Worst current item | Why it matters |
|---|---|---|---|---|
| OpenClaw | **Plugin/capability architecture plus observability.** Typed subpaths, capability registration, pre-runtime safety gates, WebSocket control plane, OTEL traces/metrics/logs. | This is the best foundation here for an extensible agent ecosystem and for serious production debugging. | **Operational complexity and security sharp edges.** The docs explicitly say OpenClaw is not a hostile multi-tenant boundary; sandbox/browser support has gaps; multiple sandbox/path bugs have been reported. | This raises the cost of safe deployment and explains a large fraction of user frustration. |
| Hermes Agent | **Out-of-box product UX plus memory ergonomics.** Setup, dashboard, sessions, insights, profiles, migration, bounded memory, gateway, and MCP integration are unusually cohesive. | This is why users so often report that Hermes feels immediately useful. | **Monolithic core plus opaque abstraction layers.** The architecture docs themselves mark many core files as large; tool/container persistence and additional abstraction can make failures harder to diagnose. | This is manageable for maintainers, but it is a long-term velocity and debuggability risk. |

### Known bugs and limitations worth taking seriously

OpenClaw's most visible failure modes cluster around sandboxing, path translation, and runtime coordination. Official/public issue reports include blocked bind mounts due to allowed-root enforcement, file-tool permission mismatches on Docker bind mounts, host workspace paths leaking into sandbox prompts where the container path differs, missing Python in some sandbox write/edit paths, skill/workspace access failures that pushed users to disable sandboxing, and a default sandbox config mismatch that broke writes for non-root users. The first-party docs also admit that the sandbox browser is not yet supported in one backend and that `sandbox.docker.binds` does not apply there.

Hermes's known pain points are different. Official docs expose browser limitations such as accessibility-tree, text-based interaction and snapshot truncation; computer-use docs note that background mode is somewhat slower and password entry is intentionally blocked; the FAQ documents platform-specific limitations such as not being able to bind multiple profiles to different chats on one WhatsApp number. Public issue/community material adds more severe edge cases: "context compaction permanently poisons sessions" after checkpoint rewind, an approval-guard bypass via user-controlled text echoing a sentinel string, SSH connection failures when credentials contain `@`, and Wayland computer-use failures for screenshot/input injection. The bundled docs also explicitly say dangerous-command checks are skipped in container backends because the container becomes the boundary, which is sound in principle but easy to misuse operationally.

## Alternatives and whether there is still room to build better

Several recent projects are explicitly or implicitly reacting against the same tradeoffs that OpenClaw and Hermes expose.

**Mini-SWE-Agent** is the most important architectural counterpoint. Its official repo calls it a "100 line" minimal software engineering agent, and the SWE-agent project now recommends Mini-SWE-Agent over the original SWE-agent because it is much simpler while matching or superseding the previous system's performance. The research benchmark I found also reports Mini-SWE-Agent outperforming Hermes Agent in one controlled research-lifecycle evaluation. That does not make Mini-SWE-Agent a substitute for a personal assistant, but it is powerful evidence that the market is moving toward simpler scaffolds where models are already agentically trained.

**OpenHands** is the strongest open-source "developer control center" alternative for code-heavy workflows. Its 2026 positioning is broader than a single-agent CLI: it presents itself as an ACP-compatible control center that can run OpenHands, Claude Code, Codex, Gemini, or other compatible agents across local, remote, or cloud backends, and it is releasing rapidly. That makes it more of an orchestration and developer-control platform than a personal-agent replacement, but in software-engineering contexts it directly competes for operator mindshare.

**Codex CLI and the Codex app** represent the proprietary end of the spectrum. OpenAI's official materials emphasize secure-by-default configuration, parallel multi-agent workflows, project-oriented threads, diff review, desktop management, and the ability to use the CLI locally or the app as a command center. In benchmark settings, Codex beats both OpenClaw and Hermes on GPT-5.4 in WildClawBench's harness comparison. This matters because "better personal agent" will increasingly be judged against polished proprietary coding-agent UX, not just against other open-source agent shells.

**Claude Code** remains a major proprietary benchmark for UX and coding workflow. Anthropic's official repo describes it as a terminal/IDE/GitHub agentic coding tool, and it is often the comparator people use when asking whether Hermes or OpenClaw are "worth it." Community threads about Hermes repeatedly frame the tradeoff as "Hermes versus Claude Code" rather than "Hermes versus OpenClaw," which is a clue that the market benchmark is increasingly product polish rather than raw openness.

**PicoClaw** is a smaller but strategically interesting signal. Its official repo positions it as an ultra-lightweight Go-based personal assistant that claims to run on very cheap hardware with less than 10 MB RAM, explicitly marketing itself on smallness and deployability. I would treat the headline efficiency claims cautiously—they are promotional and not independently validated in the sources I reviewed—but the project is real enough to have releases, active issues, observability discussions, and community requests. In market terms, PicoClaw is evidence that there is demand for "OpenClaw/Hermes functionality, but far lighter."

### Is there still an opportunity to build a more efficient or more useful agent?

Yes—decisively so. The opportunity remains for three reasons.

First, the empirical evidence does **not** support the idea that more features automatically produce a better agent. Mini-SWE-Agent's results and the research-lifecycle benchmark both suggest that low cognitive overhead, sharp primitives, and narrow control surfaces can outperform heavier shells.

Second, OpenClaw and Hermes each leave obvious whitespace. OpenClaw leaves room on onboarding, safety simplicity, local-model usability, and stable operator ergonomics. Hermes leaves room on core complexity, explainability of failure, explicit resource budgeting, and stronger machine-first observability. The fact that Hermes ships an official `hermes claw migrate` path from OpenClaw is itself evidence that displacement and replacement are active parts of the market.

Third, community complaints are not trivial edge cases; they are exactly in the most economically important zones: setup friction, safety/trust, token burn, local-model performance, brittle long workflows, and hard-to-debug failures. Those are the highest-value engineering problems left in this category.

## Combined design and prioritized roadmap

If the goal were to build a better combined successor, I would not simply "merge OpenClaw and Hermes." I would preserve OpenClaw's narrow-waist architecture and observability, preserve Hermes's operator UX and memory ergonomics, and deliberately **remove** complexity from both.

The target architecture should look like this:

```mermaid
flowchart TD
    A["User surfaces<br/>CLI / web / chat / IDE"] --> B["Thin session router"]
    B --> C["Deterministic agent kernel"]
    C --> D["Stable prompt/memory assembler"]
    C --> E["Policy engine<br/>approvals / trust / resource budgets"]
    C --> F["Tool bus<br/>MCP + native tools"]
    F --> G["Ephemeral execution runtimes<br/>container / ssh / browser"]
    C --> H["Event log + traces + replay"]
    H --> I["Dashboard / analytics / debugger"]
```

The key idea is a *deterministic kernel plus replayable event log*. OpenClaw already points toward the right machine-facing observability model with OTEL and structured diagnostics; Hermes already points toward the right user-facing product model with dashboard, sessions, and memory ergonomics. The missing piece is a small core that makes every important state transition replayable, inspectable, and budget-aware.

### Prioritized roadmap

| Priority | Improvement | What to take from OpenClaw | What to take from Hermes | Effort | Risk | Potential impact |
|---|---|---|---|---|---|---|
| Highest | **Narrow-waist core with replayable event log** | WebSocket/control-plane discipline, explicit boundaries, OTEL diagnostics. | Dashboard/session UX, insights, visible tool callbacks. | High | Medium | Very high |
| Highest | **Policy engine separated from execution backends** | Explicit trust-domain docs, plugin safety gates, per-tenant cell thinking. | Approval UX and easy operator controls. | Medium | Medium | Very high |
| Highest | **Budget-aware prompt/memory compiler** | Prompt caching knobs, TTL pruning, selective memory lanes. | Bounded memory files, delegation for token control, cross-session caching. | Medium | Low | Very high |
| High | **Ephemeral-by-default execution sandboxes** | Sandbox discipline and workspace-only default intent. | SSH backend recommendation and easy backend switching. | Medium | Medium | High |
| High | **Single setup path with graduated complexity** | Improved onboarding, mobile pairing, Control UI visibility. | `hermes setup`, `doctor`, update rollback, migration. | Medium | Low | High |
| High | **First-class benchmark harness and regression suite** | QA/CI/perf sweep culture. | Large test inventory and release accounting. | Medium | Low | High |
| Medium | **Lean native tool set plus MCP-first expansion** | Capability model for native tools. | MCP integration and tool filtering. | Low | Low | High |
| Medium | **Debuggable local-model mode** | Explicit performance/caching knobs and local-model safety guidance. | Local-endpoint support plus timeout tuning. | Medium | Low | High |
| Medium | **Modular memory providers with bounded default memory** | Active-memory "fast lane / expensive lane" design. | Core bounded memory plus optional external providers. | Medium | Medium | Medium |
| Lower | **UI shell that is agent-agnostic** | OpenClaw's control-plane/client separation. | Hermes dashboard/desktop polish and extensions. | High | Medium | Medium |

### What I would explicitly avoid copying

I would **not** copy OpenClaw's full current breadth into a new core, because a large part of its operator burden appears to come from the interaction term between breadth, fast release velocity, and many trust boundaries. The release notes themselves are full of routing, reconnect, pairing, and channel-correctness fixes, which is exactly what happens when too much surface area accumulates in one runtime.

I would also **not** copy Hermes's current level of core concentration into large orchestration files. The architecture docs are already signaling where future maintenance drag will collect, and public benchmark evidence suggests that simpler harnesses can outperform more feature-rich ones when models are already tool-capable.

### Suggested build sequence

```mermaid
timeline
    title Better combined agent roadmap
    section Foundation
      Deterministic event model and replayable traces : Phase 1
      Policy engine and budget compiler : Phase 1
    section Core product
      Minimal native tools plus MCP : Phase 2
      Bounded memory and selective recall : Phase 2
      Hermetic execution backends : Phase 2
    section Operator UX
      Setup wizard, dashboard, doctor, migration : Phase 3
      Benchmark lab and regression dashboards : Phase 3
    section Expansion
      Channel ecosystem, IDE surfaces, optional automation packs : Phase 4
```

The strategic opportunity is therefore real, but only if the new project is disciplined about scope. The winning move is not "more features than Hermes and OpenClaw combined." The winning move is a **smaller kernel, stronger budget controls, better replay/debug tooling, and clearer trust boundaries**, wrapped in a UX that is at least as smooth as Hermes's current setup and dashboard experience. That is where the unmet demand still is.
