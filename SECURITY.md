# Security Policy

## Supported Versions

Security updates are provided for the latest released version.

## Reporting A Vulnerability

Please report security vulnerabilities through GitHub private vulnerability
reporting on this repository. Do not open a public issue for a suspected
vulnerability.

Include:

- the affected version or commit,
- the platform you tested on,
- a clear reproduction path,
- the expected impact,
- whether the issue affects WireGuard profiles, Tailscale profiles, or both.

I will acknowledge valid reports and coordinate a fix before public disclosure.

## Post-Quantum Key Exchange

- Tailscale profiles embed Tailscale v1.106 or later, which uses a hybrid
  X25519 + ML-KEM-768 WireGuard handshake automatically with peers that also
  run v1.106 or later. Older peers fall back to the classic X25519 handshake.
- WireGuard profiles use the upstream WireGuard handshake (X25519), which has
  no post-quantum key exchange. Set a pre-shared key on both peers to add
  symmetric post-quantum protection.
