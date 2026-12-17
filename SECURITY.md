# Security policy

District Scheduler is a fork of [Calnode](https://github.com/Calnode/calnode), run by
Distronode Corporation.

## Supported version

| Version | Supported |
|---|---|
| The tip of `district` (image `:edge`, or the newest `:sha-<short>`) | Yes |
| Any older image digest | No: upgrade to the newest digest |

The `district` branch, as deployed. There are no release lines and no backports: a fix
lands on `district` and reaches the fleet on the next image build. If you are running an
older image digest, the fix for a reported issue is an upgrade.

## Reporting a vulnerability

Please report privately, through GitHub's private vulnerability reporting on **this**
repository: <https://github.com/distronode-corporation/district-scheduler/security/advisories/new>
(the **Security** tab, **Report a vulnerability**). That opens a private thread visible
only to you and the maintainers.

**Fallback:** email opensource@distronode.com if you cannot use GitHub's reporting.

If the issue is in upstream Calnode code rather than in this fork's changes, please also
report it to Calnode, so that every other deployment gets the fix and not just ours.

Please do not open a public issue, a pull request, or a discussion for a security report.
A public issue is a disclosure, and it is one made before there is anything for people to
upgrade to.

## What to include

Enough to reproduce it. Usually that is:

- what the problem is, and what an attacker gets out of it;
- the commit or image digest you tested;
- how you are running it, and anything non-default in your configuration;
- the steps, request, or proof-of-concept that triggers it;
- what you expected to happen instead.

If you are not sure whether something is a vulnerability, report it anyway and say so.

## What to expect

- **An acknowledgement within 2 working days.** If you have not heard anything after that,
  please post a follow-up on the same private thread in case it was missed.
- **An assessment within 7 days**: whether we agree it is a vulnerability, and how severe.
  If we do not think it is one, we will say why rather than leaving the report open.
- **A fix, or published guidance, within 30 days** of the report for a confirmed
  vulnerability. We tell you when the fix will land and when it ships; if a fix needs
  longer, we publish guidance on how to mitigate it in the meantime.
- **Credit, if you want it.** Tell us the name or handle to use, or tell us you would
  rather stay anonymous. Either is fine.

Please give us a reasonable chance to ship a fix before publishing the details.
