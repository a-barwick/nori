// Package runtime constructs and runs the Nori multi-conversation agent
// runtime over either Postgres 18 (with FORCE ROW LEVEL SECURITY) or the
// in-memory parity store.
//
// Host applications wire identity, formatting, model resolution, quotas,
// advisory context providers, durable turn observers, and extensions through
// nori.Surface, then construct a Runtime with New.
package runtime
