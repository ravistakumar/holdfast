# The plan for a hosted version

Holdfast is Apache-2.0, and the engine in this repository will stay that way. Self-hosting is not a trial: everything
in the [README](../README.md) runs on your own machine with no license key and no call home.

A managed service, Holdfast Cloud, is planned: the same engine, operated for
you, with what is tedious to run yourself: high availability, backups and
point-in-time restore, autoscaling, managed embeddings, a console, and usage
metering. It is not available yet.

Features that mostly matter to large organizations (single sign-on,
fine-grained permissions, audit export, usage quotas) will be built against
the extension interfaces already in the code (`server.Authenticator`,
`api.Authorizer`, `api.AuditSink`, `api.Meter`) rather than by changing the
engine. We say so now, before
anyone depends on it, so that the line does not move later.
