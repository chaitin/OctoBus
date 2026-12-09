# Business Attribution Dry-run Core

## Goal

Implement the deterministic first phase of Wang Jiumei's unassigned-order attribution workflow without enabling real DingTalk reception/sending or Wanzhong/DingTalk business writes.

## Architecture

```text
authorized OctoBus/OpenClaw DingTalk bridge
        |
        | narrow inbound adapter (disabled by default)
        v
ImportInput -> validation -> owner routing -> group-message draft
                                  |
trusted group reply -> batch binding -> reply state machine
                                  |
                          one reminder draft
                                  |
                       Shujian confirmation package
                                  |
                     manual Shujian reply to Wang
```

The core lives in `internal/businessattribution` and is exposed by `octobus attribution`. It persists only local JSON audit state. `DisabledExternalAdapter` is the only external adapter constructed by the first phase.

## Invariants

- Batch source is private, exactly Wang Jiumei, exact fixed trigger text, and the image message is the immediate next conversation item.
- OCR rows must be exactly numbered `1..N` once, have non-empty project/partner, no unknown fields, and meet the confidence threshold.
- The internal key is `batch_id|region|original_sequence`.
- Partner owner routing is exact full-name match. Fixed manager wins; latest follow-up is fallback; ambiguity becomes pending claim.
- Pending rows mention both fixed claimers. Claim text is `序号+由我确认`.
- `同意` only confirms unresolved rows owned by the canonical sender. `小智同学` maps to `安金彪`.
- A plain agreement is accepted only when exactly one batch is active in the conversation; otherwise the reply must quote a 单找找 batch message.
- Exception allocation applies only to explicitly listed sequences. Other owned rows still use the sent suggestion. Percentages must total 100% and are copied to both signing and receipt allocation.
- A batch has at most one reminder draft.
- The Shujian package includes raw manager replies, reply time, per-row result, conflicts, missing rows, and a proposed final text in original sequence order.
- Confirmation stores the final text only. It never sends it or writes business data.

## Deliberate Gaps

The current upstream checkout does not contain `scripts/openclaw-migration` or `services/openclaw__integration`, so this phase does not modify the existing OpenClaw bridge. The existing bridge must add a narrowly scoped mechanism to forward only the image immediately following the authorized fixed trigger message. Until that is implemented and tested, the inbound adapter remains disabled. See `docs/runbooks/business-attribution.md`.
