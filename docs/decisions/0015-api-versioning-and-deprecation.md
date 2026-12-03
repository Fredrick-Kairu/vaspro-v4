# 0015. API versioning and deprecation

**Date:** 2026-12-02 · **Status:** Accepted

Answers task 8.1's versioning question (OQ-39). It turns `.claude/rules/api.md`'s rule ("paths are versioned; breaking changes need a new version and an ADR") into a policy clients can plan around.

## Context
VASPRO's public API is what an API client calls with its token, and what the portal calls for a signed-in user. Both are generated into one public spec (`docs/portal/openapi.public_gen.yaml`) from the services' specs, by the `x-vaspro-public` marker. Clients integrate once and expect it to keep working; VASPRO needs room to improve it. Nothing is deprecated today.

## Decision

### What may change in a version
- **Additive changes stay in the version**, with no notice beyond the changelog:
  - new operations;
  - new optional request fields and parameters;
  - new response fields;
  - new values of an enum in a response;
  - new error codes for new situations;
  - new event types, and new fields in an event.
  - Clients must ignore fields and enum values they don't know.
- **Breaking changes need a new version** (`/v2/...`) and an ADR. These include:
  - removing or renaming an operation, field or parameter;
  - a new required request field;
  - a field changing type or meaning;
  - a stricter validation of what's already accepted;
  - another error code for an existing situation;
  - a changed default.
- **A fix that makes the API match its documentation isn't breaking**, even if a client relied on the bug. It goes in the changelog, marked as a fix.

### How things are retired
- **A deprecated operation or field gets at least 6 months' notice** between its announcement and its sunset.
- **A whole version** (/v1, once /v2 ships) **gets at least 12 months.**
- **In the spec:** a deprecated operation has `deprecated: true`, `x-vaspro-deprecated-at` (the announcement date) and `x-vaspro-sunset` (the date it stops working), and may name `x-vaspro-replacement`. A contract test refuses one without the dates or with a sunset less than 6 months after the announcement.
- **On every call** to a deprecated operation, the gateway answers as usual, with:
  - `Deprecation: @<announcement, Unix seconds>` (RFC 9745);
  - `Sunset: <date>` (RFC 8594).
- **The changelog** (`docs/portal/changelog.md`) lists every change by date: additions, fixes, deprecations with their sunset, and removals.
- **Notice goes to people, not only to headers and the changelog:**
  - **by email to each account's technical contacts**: the members whose role has `credentials:manage` (Admin and Developer). The email goes out on the announcement, a month before the sunset and a week before it;
  - **as a portal banner** while a deprecation is active. The portal reads the active notices from `GET /v1/notices`.
  - The emails go out through notifications (Phase 16) with the first real deprecation. The notices API is built now.
- **Every call to a deprecated operation is recorded per caller:**
  - the gateway publishes `api.deprecated_call` (the operation, account, API client or user, environment and time) to `GATEWAY_EVENTS`;
  - webhooks' ClickHouse sink stores it;
  - a staff report lists who still calls what, so VASPRO can contact them directly before a sunset.
  - Recording is best-effort: a call never fails because it couldn't be recorded.
- **After the sunset**, the operation answers `410 Gone` with a problem naming its replacement, for at least 3 months, before it's removed.

### Sandbox and live
Both environments run the same version. A deprecation applies to both at once, and the sandbox is where clients test the replacement.

## Consequences
- Every breaking change costs a version and at least a year of running both, so they're rare. Most changes must be designed additive.
- The contract test makes the dates part of the spec, and the gateway sends the headers from the spec, so they can't disagree.
- Technical contacts are defined by role, so there's nothing for an account to keep up to date. An account that wants someone else told adds them as a Developer.
- The `410 Gone` after a sunset needs a gateway rule when the first sunset arrives; it isn't built now.
