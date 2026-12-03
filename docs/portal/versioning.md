# Versioning and deprecation

VASPRO's API is versioned in the path: `/v1/...`. A version keeps working as you integrated it.

## What can change in a version

**Additive changes, at any time**, listed in the [changelog](changelog.md):
- new operations, optional request fields and parameters;
- new response fields and enum values;
- new error codes for new situations;
- new event types and event fields.

So **ignore fields and enum values you don't know**, and don't fail on them.

**Breaking changes only in a new version** (`/v2`):
- removing or renaming something;
- a new required field;
- a changed type or meaning;
- stricter validation;
- another error code for an existing situation.

## How things are retired

- **An operation or field is deprecated with at least 6 months' notice** before it stops working. **A whole version gets at least 12 months** once its successor ships.
- **Every call to something deprecated is answered as usual**, with two headers: `Deprecation` (when it was announced) and `Sunset` (when it stops working). Log them, and alert on them.
- **We tell you directly:** an email to your account's technical contacts (its Admins and Developers), a banner in the portal while a deprecation is active, and the changelog. We can also see who still calls a deprecated operation, and contact you before its sunset.
- **After the sunset** it answers `410 Gone` naming its replacement, for at least 3 months, before it's removed.

The sandbox and live always run the same version, so test a replacement in the sandbox first.
