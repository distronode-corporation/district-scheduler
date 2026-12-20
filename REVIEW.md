# Review instructions

Failure in district-scheduler means one tenant reads or books into another tenant's calendar in multi-tenant mode, or a booking page leaks an attendee's details. That's always Important.

- A claim about behavior needs a file and a line as evidence.
- If a bug is part of a pattern, say so, so every case gets fixed.
- When multi-tenant mode (`docs/MULTI_TENANT.md`, `internal/handler/tenant*.go`) changes, check that every tenant table keeps its row-level security policy and that queries on the exempt tables still name `workspace_id`.
- Read SECURITY.md before judging anything security-shaped; it states what this repo protects.
- Skip lockfiles, upstream Calnode code we have not changed, and anything CI already checks.
- Style and naming are a Nit. Report five of those at most.
