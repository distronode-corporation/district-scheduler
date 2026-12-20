# Review instructions

Failure in district-scheduler means one tenant reads or books into another tenant's calendar in multi-tenant mode, or a booking page leaks an attendee's details. That's always Important. These are examples, not the whole list.

- A claim about behavior needs a file and a line as evidence.
- If a bug is part of a pattern, say so, so every case gets fixed.
- When multi-tenant mode (`docs/MULTI_TENANT.md`, `internal/handler/tenant*.go`) changes, check that every tenant table keeps its row-level security policy and that the tables without one keep the explicit scoping `docs/MULTI_TENANT.md` gives them.
- Read SECURITY.md and `docs/SECURITY-MODEL.md` before judging anything security-shaped; they state what this repo protects.
- Skip lockfiles (but flag a new package, a changed source or integrity, or an install script in one), upstream Calnode code we have not changed, and findings that only repeat what a CI check already reports.
- Style and naming are a Nit. Report five of those at most.
