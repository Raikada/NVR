# Recorder-specific ADRs

Platform-wide ADRs (decisions binding Cloud, Management Server,
Recording Server, Web Client, and Flutter Client together) live at
[`../../../platform/docs/adr/`](../../../platform/docs/adr/). That is the right place for
any decision whose consequences cross system boundaries.

This directory is reserved for **recorder-only** ADRs: decisions whose
scope is confined to this repository (e.g. an internal package layout,
a recorder-internal performance trade-off, a choice about which Go
library to use for a recorder-local concern that has no contract
implications upstream).

| No. | Title |
|---|---|
| [0001](0001-extensions-ai-cases.md) | Extensions, the AI operator and its providers (Claude and any OpenAI-compatible server, decision 13), viewing audit, case files, the model library with local detection and the assistant's voice (decision 14), notes per recorded segment with tiered retention and footage search (decision 15), and what is shown to the assistant unasked: only more than motion, with repeats debounced (decision 16), one model for every call (decision 17), all 80 detector labels (decision 18), one event per occurrence that each later report improves (decision 19), and the assistant's harness: a journal of each conversation, recovery after a restart, compaction of long conversations and helpers that only look (decision 20), and the assistant's memory: notes, people and vehicles, face recognition on the recorder, plates, standing instructions (decision 21), and conversations at the doorbell: speech heard and spoken on the recorder, and the quick model for live spoken turns (decision 22), and the Assistant page as the assistant's home: chats that are kept, an inbox where the assistant asks the owner, profiles of people and vehicles it makes itself with a trust level, and installing a model only with the owner's approval (decision 23) |

0001 also records decisions that belong in the platform docs, which
were not available when it was written; see its first section.

## Adding a recorder-only ADR

1. Confirm the decision is genuinely repo-local. If it touches a
   canonical entity, a public API surface, or another tier, it belongs
   in [`../../../platform/docs/adr/`](../../../platform/docs/adr/) instead.
2. Pick the next free number (`NNNN-<short-kebab-title>.md`).
3. Copy the template from
   [`../../../platform/docs/adr/0000-template.md`](../../../platform/docs/adr/0000-template.md)
   and adapt it.
4. Add an entry to a future index here (when there is more than one).
