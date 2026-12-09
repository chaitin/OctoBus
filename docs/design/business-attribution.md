# Business Attribution Dry-run Core

## Goal

Implement Wang Jiumei's private-message/image ingress, image download and OCR, plus the deterministic attribution workflow, without enabling real DingTalk sending or Wanzhong/DingTalk business writes.

## Architecture

```text
authorized OctoBus/OpenClaw DingTalk bridge
        |
        | raw private callback JSON
        v
private ingress -> immediate-next-image gate -> DingTalk downloader -> OCR -> table validation
        |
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

The core lives in `internal/businessattribution` and is exposed by `octobus attribution`. It persists only local JSON audit state. Inbound download/OCR is enabled through `octobus attribution ingest`; all outbound adapters remain disabled.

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

## Current Integration Boundary

The current upstream checkout does not contain the OpenClaw migration bridge, so this repository does not open a DingTalk Stream long connection itself. The existing authorized bridge forwards raw callback JSON to `octobus attribution ingest --dingtalk-raw`; the core then enforces private/sender/conversation allowlists, exact trigger text, next-event adjacency, short TTL and duplicate protection.

The Apple Vision script is a working local OCR provider on macOS. Other OCR engines can implement the same observation JSON protocol. The test profile uses static read-only sales suggestions; production must inject the existing Wanzhong read-only resolver. External message sending and business writes remain deliberately disabled. See `docs/runbooks/business-attribution.md`.
