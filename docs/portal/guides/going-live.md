# Going live

Going live changes your credential, not your code. The address, the operations, the error codes and the webhooks are the same.

## Before you go live

The portal's go-live checklist (`getGoLiveChecklist`) shows where you are. **Creating a live API client is refused (`AUTH-4027`, naming what's left) until these are done:**
1. **Verify your account** to the starter tier or above, which an individual verification gives (`kyc_tier`).
2. **Top up your live wallet** by M-Pesa, from the portal or to VASPRO's paybill with your account number (`first_topup`).
3. **A sender ID** (`sender_id`): live messages go from VASPRO's shared sender ID, so this is already done; your own sender IDs come later.
4. **A live webhook endpoint** that has passed its verification (`callback_url`). Sandbox endpoints never receive live events.

Live clients you already have keep working. Before your first live send, also:
- **Buy SMS tokens**, or set an auto-buy rule. **Live wallets have no auto-buy rule unless you set one**, unlike sandbox wallets, so a live account with no tokens refuses sends (`BAL-4002`). The checklist's `notices` say so too.
- **For API top-ups**, add the numbers they may prompt to the payer allowlist.

## Then

1. Create a **live API client** with the scopes you need.
2. Swap its ID and secret into your configuration in place of the sandbox client's.
3. Watch the first live messages in the portal's delivery log.

Keep the sandbox client: test changes there first. Sandbox money and history never carry over to live.
