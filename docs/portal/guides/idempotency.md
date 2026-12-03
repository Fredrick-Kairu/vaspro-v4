# Idempotency

Networks fail. To make every write safe to retry, send an `Idempotency-Key` header with it: any unique value, such as a UUID you generate per operation.

```sh
-H "Idempotency-Key: $(uuidgen)"
```

- **Every write needs one** (`POST`, `PUT`, `PATCH`, `DELETE`); without it the request is refused (`VAL-4000`). The token endpoint is the one exception.
- **A repeated key returns the first answer** and does nothing again: the same message, the same top-up, no second SMS or M-Pesa prompt. So after a timeout, retry with the same key.
- **The same key with a different body is refused** (`VAL-4001`): that's a new operation and needs a new key.
- Keys are kept for 24 hours, per account (and per API client or user).
- **Secrets are never repeated.** Creating an API client, a secret or a webhook endpoint returns its secret once; a retry with the same key returns the same object with the secret `null`. If you lost it, rotate.

Generate the key when you decide to do the operation, store it with your own record (an order, a payment), and reuse it on every retry of that operation.
