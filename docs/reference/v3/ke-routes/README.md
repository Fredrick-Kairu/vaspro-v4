# Kenyan prefixes and routes, taken from the v3 code

Suggested place in the repo: `docs/reference/v3/ke-routes/`. These files are reference data copied from v3. They are not v4 design decisions.

| File | What it is | Status |
|---|---|---|
| `ke-number-prefixes.v3.json` | v3's operator-by-prefix table, the MSISDN rules, and a list of ranges to check against the Communications Authority numbering plan | derived from code: complete as far as v3 goes |
| `ke-routes.v3.json` | For each operator: v3 network name, network_regex source, hand-off queue, SMSC, gateway and sender mapping, plus the Safaricom 6D routes (CpId and PackageId) | derived from code. **network_regex for Airtel, Telkom and Equitel is in the database**: see the queries below |
| `safaricom_sender_routes.v3.csv` | 777 senders → Safaricom 6D route (`karecobulk` 425, `southwellbulk` 346, `equilibriumbulk` 4, `roodito` 1, plus 1 broken entry) | from `BulkSenders::BulkSMSSettings`; duplicate keys resolved the way PHP does it (last one wins) |
| `safaricom_sender_case_fix.v3.csv` | 393 senders → the exact case sent to Safaricom as `oa` | from `BulkSenders::SpecialMapping` |
| `other_mno_sender_names.v3.csv` | 162 senders → the name sent to Airtel, Telkom and Equitel. **Any sender not on this list goes out as `22067`** | from `AirtelMapping::BulkSenderIDMapping` |

No usernames, passwords, tokens or hosts are included. The v3 Safaricom API credentials are in the leaked config and must be replaced, not copied.

## What Phase 7 actually needs

The queue hand-offs (`VASPRO_QUICK*`, `VASPRO_OUTBOX_API`) carry **only** `network`, `network_regex`/`gateway`, `alert_type` and `short_code` for routing. **The engine** picks the SMSC, the Safaricom route, the CpId and the packageId. So for Phase 7:

* **Needed per message:**
  * the prefix → network table (`ke-number-prefixes.v3.json`);
  * `network_regex` and `alert_type` per network: Safaricom is 1 / TRANSACTIONAL, and the other operators come from the DB query below.
* **Reference only, until v4 calls a gateway directly:**
  * SMSC names;
  * the 6D routes, CpIds and PackageIds;
  * the three sender CSVs.

  These should eventually become rows in v4's sender-ID registration data (one registration per operator), not constants in code.

## Gaps only the v3 database or the engine owners can fill

Run these on a **read replica** and send back the results. None of them return personal data.

```sql
-- 1. network_regex and is_local for every network (needed for Airtel, Telkom, Equitel)
SELECT id, network_name, network_code, number_regex, sms_rate, is_local FROM networks ORDER BY id;

-- 2. Which operators each sender ID is approved on
SELECT s.short_code, n.network_code, sn.status
FROM sender_id s
JOIN sender_id_setting ss ON ss.sender_id = s.sender_id
JOIN sender_id_network sn ON sn.settings_id = ss.id
JOIN networks n ON n.id = sn.network_id
ORDER BY s.short_code, n.network_code;

-- 3. 6D token state per account (no token column selected)
SELECT cp_id, gateway, is_blocked, expiring_on FROM sdp_credentials ORDER BY cp_id;
```

Ask the engine owners:
1. Does the engine use the same sender → 6D route table, or its own copy? The v3 API uses this one only on its direct paths (SMPP and `enqueue=1`).
2. Does the engine apply the `22067` default for unmapped senders on Airtel, Telkom and Equitel?
3. What does `is_blocked = 0` mean in `sdp_credentials`? v3 returns "account is blocked" when it is 0.
