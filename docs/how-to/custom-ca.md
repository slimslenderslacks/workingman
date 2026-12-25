# Use a custom CA (VPN / TLS inspection)

Design and measurements: [docs/explanation/sandbox-custom-ca.md](../explanation/sandbox-custom-ca.md).

## When you need it

When the laptop's VPN re-signs HTTPS with a corporate CA, sandboxes do not
trust it, and inside them:

* `git` over https to github.com fails with `SSL certificate verification failed: certificate signer not trusted` (or `SSL certificate problem: ...`). acp-wrapper's **git TLS preflight** (`git ls-remote https://github.com/slimslenderslacks/workingman` from inside the sandbox) fails the launch with `git TLS preflight FAILED` in `acp-wrapper.log` and the session's error.
* the agent, when no global sbx secret targets the LLM gateway, answers only `Unable to connect to API: Self-signed certificate detected`; the **LLM TLS preflight** fails the launch with `LLM TLS preflight FAILED`.

Other failures of either probe (no git/curl in the sandbox, network policy, DNS, timeouts) only warn.
Laptops not on such a VPN leave the setting unset and nothing changes.

## Export the current corporate root (macOS keychain)

`orch setup` does this for you: it exports the keychain certificate whose
subject CN is exactly `Okta Inc Decryption Root CA` (`--ca-name` for another
one, `--ca-file` to import a PEM or DER file instead), drops duplicates and
expired copies, validates the result and prints its expiry and SHA-256. It
keeps an existing `~/.workingman/extra-ca.pem` (and says whether it matches
the keychain); `--force` replaces it. With no such certificate in the
keychain it skips the step, so it is safe on a laptop without the VPN.

```bash
orch setup
orch setup --force                                  # after the VPN's root is reissued
orch setup --ca-file corporate-ca.cer --force       # import a file instead
```

By hand, use the root's exact name: `-c "Okta"` also matches the expired `Okta Inc Root CA`.

```bash
# What is there (label + SHA-256):
security find-certificate -a -c "Okta" -Z | grep -E '"labl"|SHA-256'
mkdir -p ~/.workingman
security find-certificate -a -c "Okta Inc Decryption Root CA" -p > ~/.workingman/extra-ca.pem
openssl x509 -in ~/.workingman/extra-ca.pem -noout -subject -enddate -fingerprint -sha256
```

Generic form: `security find-certificate -a -c "<name>" -p > ~/.workingman/extra-ca.pem`.
The file must be PEM; a DER `.cer` converts with
`openssl x509 -inform DER -in corporate-ca.cer -out ~/.workingman/extra-ca.pem`.

As measured on 2026-11-23, the VPN chains to `CN=Okta Inc Decryption Root CA, O=Okta`
(valid 2025-11-17 .. 2030-11-16), SHA-256
`A3:9F:E4:9D:3A:F8:98:39:2D:62:A4:62:38:70:50:30:99:DE:1B:C0:7A:20:E5:F8:E1:A7:57:96:F3:57:79:9A`.
To see what the VPN presents now: `openssl s_client -connect github.com:443 -servername github.com -showcerts </dev/null | grep -E '^ *[0-9] s:|i:'`.

**The sample `/Users/jim.clark/orch/sandbox-ca-certs/corporate-ca.cer` will not work.**
It is DER, it is `CN=Okta Inc Root CA` (not the root the VPN chains to), and it
**expired** (`notAfter=Dec 14 22:30:17 2025 GMT`). An expired anchor is useless:
curl, git and node all refuse to chain to it. Whenever the VPN's root is
reissued, re-export it and re-run `workingman-check-ca`.

## Enable it on this laptop

* `workingman-service` (`brew services start workingman`): `orch setup` records the bundle as `extra_ca_certs` in `~/.workingman/daemon.yaml` ([setup.md § daemon.yaml](setup.md#daemonyaml)), and service.sh exports it as `WORKINGMAN_EXTRA_CA_CERTS` (orch reads it; the script echoes it). In a checkout, `WORKINGMAN_EXTRA_CA_CERTS=… scripts/service.sh` overrides the file.
* `workingman-sbx-create`: reads the same variable, or `--extra-ca-certs PEM`.

orch exits at startup if the file is unreadable or holds no PEM certificate,
and warns about expired certs. Every launch then installs the CA into the
sandbox (`/usr/local/share/ca-certificates/workingman-extra-ca.crt` +
`update-ca-certificates`) before the preflights run.

| orch flag | Environment variable | Meaning |
|---|---|---|
| `--extra-ca-certs <pem>` | `WORKINGMAN_EXTRA_CA_CERTS` | PEM bundle of extra CAs every sandbox must trust. Validated at startup: orch exits if the file is unreadable or holds no PEM `CERTIFICATE` block (a DER file gets an `openssl x509 -inform DER` hint), and warns with subject and `notAfter` about an expired cert. Handed to every sandbox-creating path (`acp-wrapper --extra-ca-certs`, which re-validates it per launch; the terminal-tab and `:session` paths). On every launch, after `sbx create` and its policies or on a reused sandbox, it is installed into the sandbox's system trust store by an idempotent `sbx exec` ([explanation/sandbox-custom-ca.md](../explanation/sandbox-custom-ca.md) §4.3). A failed install fails the launch. Empty (the default) changes nothing. |

The flag wins over the environment variable. orch writes the effective value
to the audit log as `extra_ca_config` and to the state snapshot as
`extra_ca_certs`. `workingman-service` passes no flag (orch reads the variable itself,
which service.sh sets from daemon.yaml's `extra_ca_certs`).

The LLM and git TLS preflights that catch a missing CA are described in
[llm-gateway.md](llm-gateway.md#what-every-launch-checks).

## Prove it: workingman-check-ca

```bash
workingman-check-ca ~/.workingman/extra-ca.pem
workingman-check-ca                              # uses $WORKINGMAN_EXTRA_CA_CERTS
```

(In a source checkout: `scripts/check-ca.sh` or `task check:ca -- <pem>`.)

* prints each cert's subject, issuer, notAfter and SHA-256, and flags expired ones loudly
* creates a throwaway probe sandbox `ca-probe-<pid>` like the daemon (`sbx create claude -t $ACP_IMAGE --pull missing`, plus `--kit $ACP_KIT` when set; `workingman-sbx-create`'s defaults) and allows `github.com,api.anthropic.com` for it
* runs `git ls-remote https://github.com/slimslenderslacks/workingman HEAD`, `curl https://github.com` and `curl https://api.anthropic.com` **without** the CA, installs it with the daemon's script (from `sbx-create.sh`'s heredoc; run twice to check idempotence), then runs them again **with** it
* if `sbx stop` exists, stops the probe and re-probes without re-installing (informational)
* prints a probe × without/with table and removes the probe sandbox on exit

It exits non-zero unless every probe passes with the CA and at least one cert
is unexpired. On the VPN, the expected result is CERT-FAIL without and ok with.
If everything passes without the CA, the network does not need one right now.
