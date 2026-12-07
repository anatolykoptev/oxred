# Security policy

Report a vulnerability through GitHub private vulnerability reporting:
<https://github.com/anatolykoptev/oxred/security/advisories/new> — or open the repository's Security tab and choose "Report a vulnerability". Do not open a public issue for it.

Include the affected version or commit, the repository and command needed to reproduce the problem, the impact you observe, and whether test code executed by oxred crossed an isolation boundary. A proof of concept may use a throwaway fixture repository; do not include secrets, customer data or private hostnames.

## What counts as a sandbox escape

For oxred, a sandbox escape is a way for code under test, running through oxred with the sandbox reported as `on`, to cross a boundary that `isolate.go` or `sandbox.go` is intended to enforce. Examples include test code that:

- writes outside its private run directory, or writes into the run directory's protected `out/` area;
- reads user files outside the explicitly allowed toolchain, object-store, linked-copy and run-directory paths;
- reaches the network, a host loopback listener that was not allowed with `--loopback-port`, the Keychain, the pasteboard, LaunchServices or Apple Events;
- writes into the caller's checkout, into the source of a `--link` copy, or into the caller's shared Go build cache;
- makes oxred execute commands from git configuration planted inside the throwaway clone;
- obtains credentials or credential-bearing environment variables that oxred intended to withhold.

A report about any of those is a security report even when the verifier still prints a plausible verdict.

Running on a non-macOS system, passing `--no-sandbox`, or oxred reporting `sandbox: off` is not itself an escape: the tool documents and reports that the sandbox is absent there. Likewise, a malicious test that merely fingerprints a revert and intentionally fails is an integrity limitation described in `docs/limits.md`, not a sandbox escape, unless it also crosses one of the boundaries above.
