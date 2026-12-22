# Security

## Reporting a vulnerability

Please report security problems privately, through GitHub's
[private vulnerability reporting](https://github.com/DanielHou315/Open-Lenovo-Cloud/security/advisories/new),
not in a public issue.

## Never post publicly

Issues, logs and screenshots are public. Before you share them, remove:

- anything from the data folder (`~/.local/share/open-lenovo-cloud`): `session.json` holds your
  sign-in, and `machine-id` your device identity;
- the address you pasted during `olc-sync login`, which carries a sign-in code;
- your NAS's serial number, virtual IP (`25.x.x.x`), Lenovo device domain, and group IDs;
- MemeNet account names, passwords and tokens used with `olc-vpn`.

If you posted any of these, change your Lenovo account password, then sign in again with
`olc-sync login`.
