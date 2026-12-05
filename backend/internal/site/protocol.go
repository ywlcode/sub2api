package site

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// Row keys and table names are validated against a fixed repository allowlist.
// RawMessage preserves PostgreSQL decimal precision across the control plane.
type Row struct {
	Table string          `json:"table"`
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value,omitempty"`
}

func (r Row) Identity() string { return r.Table + ":" + r.Key }

type Event struct {
	ID      int64           `json:"id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// Use the HTTP RawMessage encoding, including HTML escaping. Decoding into
// floats would lose billing precision; hashing raw JSONB would retain whitespace
// absent from legacy wire receipts. Key order and number spelling stay intact.
func EventDigest(e Event) string {
	encoded, err := json.Marshal(e.Payload)
	if err != nil {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(e.Kind + "\x00"))
	_, _ = h.Write(encoded)
	return hex.EncodeToString(h.Sum(nil))
}

func ValidReplicaID(id string) bool {
	if id == "" {
		return true
	} // Upgraded databases retain their legacy namespace.
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}

func (p Peer) StorageID() string {
	if p.ReplicaID == "" {
		return p.ID
	}
	return p.ID + "@" + p.ReplicaID
}

func ValidReceiptDigests(ids []int64, digests map[int64]string) bool {
	if len(ids) != len(digests) {
		return false
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		digest := digests[id]
		if id <= 0 || seen[id] || len(digest) != 64 || strings.ToLower(digest) != digest {
			return false
		}
		seen[id] = true
		if _, err := hex.DecodeString(digest); err != nil {
			return false
		}
	}
	return true
}

type ReceiptStore interface {
	ReplicaID() string
	PendingReceipts(context.Context) (map[int64]string, error)
}

type SyncRequest struct {
	catalog        string           // optional HTTP header, never part of the configuration/receipt budget
	observeCatalog func(string)     // withdraw on contrary headers even if the response body is subsequently lost
	WantEgress     bool             `json:"want_egress,omitempty"`
	ReplicaID      string           `json:"replica_id,omitempty"`
	PendingDigests map[int64]string `json:"pending_digests,omitempty"`
	Protocol       int              `json:"protocol"`
	NodeID         string           `json:"node_id"`
	Version        string           `json:"version"`
	Schema         string           `json:"schema"`
	Events         []Event          `json:"events,omitempty"`
	PendingIDs     []int64          `json:"pending_ids,omitempty"`
	TargetVersion  string           `json:"target_version,omitempty"`
	Cursor         string           `json:"cursor,omitempty"`
}

type SyncResponse struct {
	peerZstd       bool             // from the HTTP response; deliberately outside the signed/hashed JSON contracts
	catalog        string           // validated header on this particular configuration page
	Egress         *EgressSettings  `json:"egress,omitempty"`
	ReceiptDigests map[int64]string `json:"receipt_digests,omitempty"`
	Protocol       int              `json:"protocol"`
	PrimaryID      string           `json:"primary_id"`
	NodeID         string           `json:"node_id"`
	BaseVersion    string           `json:"base_version"`
	Version        string           `json:"version"`
	Schema         string           `json:"schema"`
	Full           bool             `json:"full"`
	Rows           []Row            `json:"rows"`
	Acknowledged   []int64          `json:"acknowledged"`
	Rejected       []Rejection      `json:"rejected,omitempty"`
	Cursor         string           `json:"cursor,omitempty"`
}

type Snapshot struct {
	ReceiptDigests map[int64]string
	Schema         string
	Rows           []Row
	Acknowledged   []int64
	Rejected       []Rejection
	Version        string
	Full           bool
	Cursor         string
}

// Store performs all monetary mutations, receipt acknowledgements and replica
// installation transactionally. Network handlers never implement billing.
type Store interface {
	Export(context.Context, Peer, []Event, []int64) (Snapshot, error)
	Pending(context.Context, int) ([]Event, error)
	PendingIDs(context.Context) ([]int64, error)
	Install(context.Context, SyncResponse) error
	Schema() string
	MatchLocalModel(key, model, endpoint string) bool
}

func snapshotVersion(s Snapshot) string {
	h := sha256.New()
	_, _ = h.Write([]byte(s.Schema))
	rows := append([]Row(nil), s.Rows...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Identity() < rows[j].Identity() })
	for _, r := range rows {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", r.Identity(), r.Value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func diffRows(previous, current []Row) []Row {
	old := make(map[string]Row, len(previous))
	for _, r := range previous {
		old[r.Identity()] = r
	}
	var diff []Row
	for _, r := range current {
		before, exists := old[r.Identity()]
		if !exists || string(before.Value) != string(r.Value) {
			diff = append(diff, r)
		}
		delete(old, r.Identity())
	}
	for _, r := range old {
		r.Value = nil
		diff = append(diff, r)
	}
	sort.Slice(diff, func(i, j int) bool { return diff[i].Identity() < diff[j].Identity() })
	return diff
}

// Receipt rejections are durable evidence, never silently accepted charges.
type Rejection struct {
	Attempts  int    `json:"attempts,omitempty"`
	ID        int64  `json:"id"`
	Reason    string `json:"reason"`
	Retryable bool   `json:"retryable,omitempty"`
}
type DeliveryResponse struct {
	ReceiptDigests map[int64]string `json:"receipt_digests,omitempty"`
	Protocol       int              `json:"protocol"`
	NodeID         string           `json:"node_id"`
	Acknowledged   []int64          `json:"acknowledged"`
	Rejected       []Rejection      `json:"rejected,omitempty"`
}
type DeliveryStore interface {
	Deliver(context.Context, Peer, []Event) (DeliveryResponse, error)
	MarkDelivered(context.Context, DeliveryResponse) error
	ExportPage(context.Context, Peer, SyncRequest) (Snapshot, error)
}

type ContractStore interface {
	AcceptConfigSchema(string) bool
	AcceptEventSchema(string) bool
	EventSchema() string
}

func acceptsConfig(store Store, schema string) bool {
	if contracts, ok := store.(ContractStore); ok {
		return contracts.AcceptConfigSchema(schema)
	}
	return schema == store.Schema()
}

func acceptsEvents(store Store, schema string) bool {
	if contracts, ok := store.(ContractStore); ok {
		return contracts.AcceptEventSchema(schema)
	}
	return schema == store.Schema()
}

const MaxPendingBills = 4096
const DeliveryBatch = 512
