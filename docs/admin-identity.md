# Verify a platform administrator

Send `GET /api/admin/identity` to the **platform API** with the same
application user bearer token intended for the command. No UID, role or
target is accepted from the caller. The response is private and uncached.

```json
{ "uid": "operator-123", "role": "admin", "deploymentTargetId": "example-central" }
```

The platform authenticates an active account, reads its current admin role
and checks the configured deployment against the database's recorded target.
The caller must match the UID, role and target to its selected environment
before proceeding. Every later API call still performs its own authorization.

A missing or invalid token returns 401. Inactive accounts and users without
the admin role receive 403. If the deployment cannot be verified, the
endpoint returns 503. Treat any unexpected response, including 404 from an
older platform deployment, as a failed check. Upgrade the platform API before
enabling this check in clients. Never retry a failed request through direct
database access.
