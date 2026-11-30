#!/usr/bin/env python3
"""Anonymise a captured v3 contract sample before it is committed.

Usage:  python3 -I anonymise.py <in-file> <out-file>
Works on JSON files and on raw HTTP lines / query strings (anything else).

Rules (from the Phase 7 brief):
  * Phone numbers -> reserved test range 254700000001..254700000099, mapped
    consistently inside one file (the same real number always gets the same
    test number). Formats handled: 2547XXXXXXXX, 2541XXXXXXXX, +254..., 07/01XXXXXXXX.
  * Message text -> same length and same character set: letters become x/X,
    digits become 0, everything else (spaces, punctuation, emoji, non-Latin)
    is kept, so GSM-7 vs UCS-2 and the page count stay the same.
  * Credentials -> 'X' repeated to the original length.
  * Person names -> 'TEST' padded with X to the original length.
Correlators, IDs, status codes and timestamps are kept: they are not personal.
Always eyeball the output before committing it.
"""
import json, re, sys, urllib.parse

PHONE = re.compile(r"(?<!\d)(?:\+?254|0)(7\d{8}|1\d{8})(?!\d)")
SECRET_KEYS = {"password", "pass", "token", "apikey", "api_key", "username", "user", "auth_token",
               "authorization", "securitycredential", "initiatorname", "consumer_key", "consumer_secret"}
TEXT_KEYS = {"message", "text", "kmp_message", "msg", "body", "resultdesc_customer", "payernarration"}
NAME_KEYS = {"firstname", "middlename", "lastname", "receiverpartypublicname", "name"}
KEEP_VALUES = {"auth_token_api", "auth_token"}  # v3 constants, not secrets

class Phones:
    def __init__(self): self.map = {}
    def sub(self, s):
        def rep(m):
            key = m.group(1)
            if key not in self.map:
                n = len(self.map) + 1
                if n > 99: raise SystemExit("more than 99 distinct numbers; split the file")
                self.map[key] = "2547000000%02d" % n
            return self.map[key]
        return PHONE.sub(rep, s)

def scramble_text(s):
    out = []
    for ch in s:
        if "a" <= ch <= "z": out.append("x")
        elif "A" <= ch <= "Z": out.append("X")
        elif "0" <= ch <= "9": out.append("0")
        else: out.append(ch)
    return "".join(out)

def pad(s, word=""):
    s = str(s)
    return (word + "X" * len(s))[:len(s)] if word else "X" * len(s)

def walk(v, phones, key=""):
    k = key.lower()
    if isinstance(v, dict):
        return {kk: walk(vv, phones, kk) for kk, vv in v.items()}
    if isinstance(v, list):
        # Daraja style [{"Key"/"Name": ..., "Value": ...}]
        res = []
        for it in v:
            if isinstance(it, dict) and "Value" in it and ("Name" in it or "Key" in it):
                label = str(it.get("Name", it.get("Key", "")))
                it = dict(it); it["Value"] = walk(it["Value"], phones, label)
                res.append(it)
            else:
                res.append(walk(it, phones, key))
        return res
    if isinstance(v, str):
        if v in KEEP_VALUES: return v
        if k in SECRET_KEYS: return pad(v)
        if k in NAME_KEYS: return phones.sub(pad(v, "TEST")) if not PHONE.search(v) else phones.sub(v.split(" - ")[0]) + " - " + pad(v.split(" - ")[-1], "TEST")
        if k in TEXT_KEYS: return scramble_text(v)
        if k == "dlrvalue" and "text:" in v:  # SMSC DLR text carries the first 20 chars of the SMS
            head, tail = v.split("text:", 1)
            return phones.sub(head) + "text:" + scramble_text(tail)
        return phones.sub(v)
    if isinstance(v, int) and not isinstance(v, bool) and PHONE.fullmatch(str(v)):
        return int(phones.sub(str(v)))
    return v

def anon_query(line, phones):
    # GET lines and form bodies: decode each param, apply the same key rules, re-encode.
    def fix(qs):
        pairs = urllib.parse.parse_qsl(qs, keep_blank_values=True)
        return urllib.parse.urlencode([(k, walk(val, phones, k)) for k, val in pairs], safe="%:/")
    if "?" in line:
        head, qs = line.split("?", 1)
        return head + "?" + fix(qs.strip()) + "\n"
    if "=" in line and "&" in line and " " not in line.strip():
        return fix(line.strip()) + "\n"
    return phones.sub(line)

def main(src, dst):
    phones = Phones()
    raw = open(src, encoding="utf-8").read()
    try:
        data = json.loads(raw)
        out = json.dumps(walk(data, phones), indent=2, ensure_ascii=False) + "\n"
    except json.JSONDecodeError:
        out = "".join(anon_query(l, phones) for l in raw.splitlines(keepends=True))
    open(dst, "w", encoding="utf-8").write(out)
    print(f"{dst}: {len(phones.map)} phone number(s) replaced")

if __name__ == "__main__":
    if len(sys.argv) != 3: raise SystemExit(__doc__)
    main(sys.argv[1], sys.argv[2])
