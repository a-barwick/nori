package memstore

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"math"
	"sort"
	"time"
)

// Digest computes a bit-for-bit deterministic SHA-256 hex digest of all
// persisted state across records, leases, wakes, outbox, events, usage,
// quota buckets, and quota reservations.
func (s *Store) Digest() string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	h := sha256.New()
	d := s.data

	// 1. records
	writeStr(h, "records")
	recKeys := make([]recordKey, 0, len(d.records))
	for k := range d.records {
		recKeys = append(recKeys, k)
	}
	sort.Slice(recKeys, func(i, j int) bool {
		a, b := recKeys[i], recKeys[j]
		if a.namespaceID != b.namespaceID {
			return a.namespaceID < b.namespaceID
		}
		if a.agentID != b.agentID {
			return a.agentID < b.agentID
		}
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		return a.key < b.key
	})
	writeInt64(h, int64(len(recKeys)))
	for _, k := range recKeys {
		r := d.records[k]
		writeStr(h, r.NamespaceID)
		writeStr(h, r.AgentID)
		writeStr(h, r.Kind)
		writeStr(h, r.Key)
		writeStr(h, string(r.Visibility))
		writeStr(h, r.SourceActorID)
		writeInt64(h, r.Revision)
		writeBytes(h, r.Payload)
		writeTime(h, r.CreatedAt)
		writeTime(h, r.UpdatedAt)
	}

	// 2. leases
	writeStr(h, "leases")
	leaseKeys := make([]laneKey, 0, len(d.leases))
	for k := range d.leases {
		leaseKeys = append(leaseKeys, k)
	}
	sortLaneKeys(leaseKeys)
	writeInt64(h, int64(len(leaseKeys)))
	for _, k := range leaseKeys {
		l := d.leases[k]
		writeStr(h, l.NamespaceID)
		writeStr(h, l.AgentID)
		writeStr(h, l.LaneKey)
		writeStr(h, l.Token)
		writeStr(h, l.WorkerID)
		writeTime(h, l.ExpiresAt)
		writeTime(h, l.UpdatedAt)
	}

	// 3. wakes
	writeStr(h, "wakes")
	wakeKeys := make([]laneKey, 0, len(d.wakes))
	for k := range d.wakes {
		wakeKeys = append(wakeKeys, k)
	}
	sortLaneKeys(wakeKeys)
	writeInt64(h, int64(len(wakeKeys)))
	for _, k := range wakeKeys {
		w := d.wakes[k]
		writeStr(h, w.NamespaceID)
		writeStr(h, w.AgentID)
		writeStr(h, w.LaneKey)
		writeTime(h, w.DueAt)
		writeStr(h, w.Reason)
		writeInt64(h, w.Generation)
		writeTime(h, w.CreatedAt)
		writeTime(h, w.UpdatedAt)
	}

	// 4. outbox
	writeStr(h, "outbox")
	outboxKeys := make([]outboxKey, 0, len(d.outbox))
	for k := range d.outbox {
		outboxKeys = append(outboxKeys, k)
	}
	sort.Slice(outboxKeys, func(i, j int) bool {
		a, b := outboxKeys[i], outboxKeys[j]
		if a.namespaceID != b.namespaceID {
			return a.namespaceID < b.namespaceID
		}
		if a.agentID != b.agentID {
			return a.agentID < b.agentID
		}
		return a.id < b.id
	})
	writeInt64(h, int64(len(outboxKeys)))
	for _, k := range outboxKeys {
		e := d.outbox[k]
		writeStr(h, e.ID)
		writeStr(h, e.NamespaceID)
		writeStr(h, e.AgentID)
		writeStr(h, e.ConversationID)
		writeStr(h, e.TurnID)
		writeStr(h, e.Kind)
		writeBytes(h, e.Payload)
		writeInt64(h, int64(e.Attempts))
		writeTime(h, e.AvailableAt)
		writeTimePtr(h, e.DeliveredAt)
		writeTime(h, e.CreatedAt)
	}

	// 5. events
	writeStr(h, "events")
	eventKeys := make([]eventKey, 0, len(d.events))
	for k := range d.events {
		eventKeys = append(eventKeys, k)
	}
	sort.Slice(eventKeys, func(i, j int) bool {
		a, b := eventKeys[i], eventKeys[j]
		if a.namespaceID != b.namespaceID {
			return a.namespaceID < b.namespaceID
		}
		if a.agentID != b.agentID {
			return a.agentID < b.agentID
		}
		return a.id < b.id
	})
	writeInt64(h, int64(len(eventKeys)))
	for _, k := range eventKeys {
		e := d.events[k]
		writeInt64(h, e.Seq)
		writeStr(h, e.ID)
		writeStr(h, e.NamespaceID)
		writeStr(h, e.AgentID)
		writeStr(h, e.ConversationID)
		writeStr(h, e.TaskID)
		writeStr(h, e.TurnID)
		writeStr(h, e.Kind)
		writeBytes(h, e.Payload)
		writeTime(h, e.CreatedAt)
	}

	// 6. usage
	writeStr(h, "usage")
	usageKeys := make([]usageKey, 0, len(d.usage))
	for k := range d.usage {
		usageKeys = append(usageKeys, k)
	}
	sort.Slice(usageKeys, func(i, j int) bool {
		a, b := usageKeys[i], usageKeys[j]
		if a.namespaceID != b.namespaceID {
			return a.namespaceID < b.namespaceID
		}
		if a.agentID != b.agentID {
			return a.agentID < b.agentID
		}
		return a.id < b.id
	})
	writeInt64(h, int64(len(usageKeys)))
	for _, k := range usageKeys {
		u := d.usage[k]
		writeStr(h, u.ID)
		writeStr(h, u.NamespaceID)
		writeStr(h, u.AgentID)
		writeStr(h, u.ActorID)
		writeStr(h, u.ConversationID)
		writeStr(h, u.TurnID)
		writeStr(h, u.TaskID)
		writeStr(h, u.Scope)
		writeStr(h, u.Provider)
		writeStr(h, u.Model)
		writeStr(h, string(u.BillingSource))
		writeInt64(h, u.InputTokens)
		writeInt64(h, u.OutputTokens)
		writeInt64(h, u.CacheReadTokens)
		writeInt64(h, u.CacheWriteTokens)
		writeFloat64(h, u.EstimatedUSD)
		writeFloat64(h, u.CostUSD)
		writeBool(h, u.CostKnown)
		writeStr(h, u.RequestStatus)
		writeTime(h, u.CreatedAt)
	}

	// 7. quota_buckets
	writeStr(h, "quota_buckets")
	bucketKeys := make([]quotaBucketKey, 0, len(d.quotaBuckets))
	for k := range d.quotaBuckets {
		bucketKeys = append(bucketKeys, k)
	}
	sort.Slice(bucketKeys, func(i, j int) bool {
		a, b := bucketKeys[i], bucketKeys[j]
		if a.namespaceID != b.namespaceID {
			return a.namespaceID < b.namespaceID
		}
		return a.windowBucket < b.windowBucket
	})
	writeInt64(h, int64(len(bucketKeys)))
	for _, k := range bucketKeys {
		b := d.quotaBuckets[k]
		writeStr(h, b.NamespaceID)
		writeStr(h, b.WindowBucket)
		writeFloat64(h, b.ReservedUSD)
		writeFloat64(h, b.SettledUSD)
		writeInt64(h, b.ReservedTokens)
		writeInt64(h, b.SettledTokens)
		writeInt64(h, b.CallCount)
		writeTime(h, b.UpdatedAt)
	}

	// 8. quota_reservations
	writeStr(h, "quota_reservations")
	resKeys := make([]quotaReservationKey, 0, len(d.quotaReservations))
	for k := range d.quotaReservations {
		resKeys = append(resKeys, k)
	}
	sort.Slice(resKeys, func(i, j int) bool {
		a, b := resKeys[i], resKeys[j]
		if a.namespaceID != b.namespaceID {
			return a.namespaceID < b.namespaceID
		}
		return a.reservationID < b.reservationID
	})
	writeInt64(h, int64(len(resKeys)))
	for _, k := range resKeys {
		r := d.quotaReservations[k]
		writeStr(h, r.ID)
		writeStr(h, r.NamespaceID)
		writeStr(h, r.AgentID)
		writeStr(h, r.WindowBucket)
		writeFloat64(h, r.ReservedUSD)
		writeInt64(h, r.ReservedTokens)
		writeInt64(h, r.ReservedCalls)
		writeBool(h, r.Settled)
		writeFloat64(h, r.ActualUSD)
		writeInt64(h, r.ActualTokens)
		writeBool(h, r.Success)
		writeTime(h, r.CreatedAt)
		writeTimePtr(h, r.SettledAt)
	}

	return hex.EncodeToString(h.Sum(nil))
}

func sortLaneKeys(keys []laneKey) {
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.namespaceID != b.namespaceID {
			return a.namespaceID < b.namespaceID
		}
		if a.agentID != b.agentID {
			return a.agentID < b.agentID
		}
		return a.laneKey < b.laneKey
	})
}

func writeStr(h hash.Hash, s string) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(s)))
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(s))
}

func writeBytes(h hash.Hash, b []byte) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(len(b)))
	_, _ = h.Write(buf[:])
	_, _ = h.Write(b)
}

func writeInt64(h hash.Hash, v int64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(v))
	_, _ = h.Write(buf[:])
}

func writeFloat64(h hash.Hash, v float64) {
	if v == 0 {
		v = 0
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(v))
	_, _ = h.Write(buf[:])
}

func writeBool(h hash.Hash, v bool) {
	if v {
		_, _ = h.Write([]byte{1})
		return
	}
	_, _ = h.Write([]byte{0})
}

func writeTime(h hash.Hash, t time.Time) {
	if t.IsZero() {
		_, _ = h.Write([]byte{0})
		return
	}
	utc := t.UTC()
	var buf [13]byte
	buf[0] = 1
	binary.BigEndian.PutUint64(buf[1:9], uint64(utc.Unix()))
	binary.BigEndian.PutUint32(buf[9:13], uint32(utc.Nanosecond()))
	_, _ = h.Write(buf[:])
}

func writeTimePtr(h hash.Hash, tp *time.Time) {
	if tp == nil {
		_, _ = h.Write([]byte{0})
		return
	}
	_, _ = h.Write([]byte{1})
	writeTime(h, *tp)
}
