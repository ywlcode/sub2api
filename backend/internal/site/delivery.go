package site

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/bodycompression"
	"github.com/gin-gonic/gin"
)

func (m *Manager) peer(c *gin.Context) *Peer {
	if m.cfg.EffectiveMode() != Primary {
		c.AbortWithStatus(http.StatusNotFound)
		return nil
	}
	auth := c.GetHeader("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		token := strings.TrimPrefix(auth, "Bearer ")
		for i := range m.cfg.Peers {
			p := &m.cfg.Peers[i]
			if subtle.ConstantTimeCompare([]byte(p.Token), []byte(token)) == 1 {
				return p
			}
		}
	}
	c.AbortWithStatus(http.StatusUnauthorized)
	return nil
}
func decodeSiteRequest(c *gin.Context, target any) error {
	wire := &io.LimitedReader{R: http.MaxBytesReader(c.Writer, c.Request.Body, maxSyncBody+1), N: maxSyncBody + 1}
	reader, err := bodycompression.Reader(wire, strings.Join(c.Request.Header.Values("Content-Encoding"), ","))
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	err = decodeLimited(reader, target, maxSyncBody)
	if wire.N == 0 {
		return errors.New("site request exceeds wire limit")
	}
	return err
}
func (m *Manager) DeliveryHandler(c *gin.Context) {
	peer := m.peer(c)
	if peer == nil {
		return
	}
	store, ok := m.store.(DeliveryStore)
	if !ok {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	var input SyncRequest
	if err := decodeSiteRequest(c, &input); err != nil || input.Protocol != ProtocolVersion || input.NodeID != peer.ID || !acceptsEvents(m.store, input.Schema) || len(input.Events) > DeliveryBatch || !ValidReplicaID(input.ReplicaID) {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	storagePeer := *peer
	storagePeer.ReplicaID = input.ReplicaID
	output, err := store.Deliver(ctx, storagePeer, input.Events)
	if err != nil {
		slog.Warn("site event delivery failed", "node", peer.ID, "error", err)
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	encodeSiteResponse(c, output)
}

type siteTransfer struct {
	uploadJSON, uploadWire     int
	downloadJSON, downloadWire int64
}

func (m *Manager) postSite(ctx context.Context, client *http.Client, path string, input *SyncRequest, output any) (stats siteTransfer, err error) {
	raw, err := marshalSyncRequest(input, maxSyncBody)
	if err != nil {
		return stats, err
	}
	packed, encoding, err := bodycompression.Pack(ctx, raw, m.peerZstd.Load())
	if err != nil {
		return stats, err
	}
	stats.uploadJSON, stats.uploadWire = len(raw), len(packed)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(m.cfg.PrimaryURL, "/")+path, bytes.NewReader(packed))
	if err != nil {
		return stats, err
	}
	req.Header.Set("Authorization", "Bearer "+m.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	req.Header.Set("Accept-Encoding", siteEncodings)
	switch path {
	case DeliveryPath:
		var finish func(error)
		req, finish = traceEventUpload(req, len(input.Events), len(packed))
		defer func() { finish(err) }()
	case SyncPath:
		if input.catalog != "" {
			req.Header.Set(catalogHeader, input.catalog)
		}
		var finish func(error)
		req, finish = traceSiteTransfer(req, "site synchronization transfer failed", true)
		defer func() { finish(err) }()
	}
	resp, err := client.Do(req)
	if err != nil {
		return stats, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// A rolled-back primary rejects zstd control requests. The normal
		// synchronization/outbox loop may try again; never replay a POST here.
		if encoding == "zstd" && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnsupportedMediaType) {
			m.peerZstd.Store(false)
		}
		return stats, &siteHTTPError{path: path, status: resp.StatusCode}
	}
	if page, ok := output.(*SyncResponse); ok && input.catalog != "" {
		root := resp.Header.Get(catalogHeader)
		if root == "=" {
			root = input.catalog
		}
		if !validCatalogDigest(root) {
			root = ""
		}
		page.catalog = root
		if input.observeCatalog != nil {
			input.observeCatalog(root)
		}
	}
	wire := &countingReader{r: io.LimitReader(resp.Body, maxSyncBody+1)}
	reader, err := bodycompression.Reader(wire, strings.Join(resp.Header.Values("Content-Encoding"), ","))
	if err != nil {
		return stats, err
	}
	defer func() { _ = reader.Close() }()
	decoded := &countingReader{r: reader}
	err = decodeLimited(decoded, output, maxSyncBody)
	// A cancelled connection can surface as EOF in the middle of JSON.
	// Report the request deadline so the existing sync retry policy applies.
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	if err == nil && wire.n > maxSyncBody {
		err = errors.New("site response exceeds wire limit")
	}
	if page, ok := output.(*SyncResponse); ok && err == nil && path == SyncPath {
		page.peerZstd = acceptsCoding(strings.Join(resp.Header.Values("Accept-Encoding"), ","), "zstd")
	}
	stats.downloadJSON, stats.downloadWire = decoded.n, wire.n
	return stats, err
}

func validateReceipts(ids []int64, accepted []int64, rejected []Rejection, complete bool) error {
	sent := make(map[int64]bool, len(ids))
	for _, id := range ids {
		sent[id] = true
	}
	seen := map[int64]bool{}
	check := func(id int64) error {
		if !sent[id] || seen[id] {
			return errors.New("invalid event acknowledgement")
		}
		seen[id] = true
		return nil
	}
	for _, id := range accepted {
		if err := check(id); err != nil {
			return err
		}
	}
	for _, r := range rejected {
		if r.Reason == "" {
			return errors.New("missing rejection reason")
		}
		if err := check(r.ID); err != nil {
			return err
		}
	}
	if complete && len(seen) != len(sent) {
		return errors.New("incomplete event acknowledgement")
	}
	return nil
}

func (m *Manager) postDelivery(parent context.Context, input *SyncRequest, output *DeliveryResponse) (err error) {
	targets := []forwardTarget{{priority: 1}}
	if m.cfg.Egress != nil {
		targets = m.cfg.Egress.controlTargets(1)
	}
	for attempt, target := range targets {
		if parent.Err() != nil {
			return parent.Err()
		}
		attemptCtx := parent
		cancel := func() {}
		if _, bounded := parent.Deadline(); bounded {
			timeout := boundedControlAttemptTimeout(parent, 30*time.Second, len(targets)-attempt)
			if timeout <= 0 {
				return context.DeadlineExceeded
			}
			attemptCtx, cancel = context.WithTimeout(parent, timeout)
		}
		if m.cfg.Egress != nil {
			attemptCtx = context.WithValue(attemptCtx, forwardProxyOverrideKey{}, target)
		}
		var candidate DeliveryResponse
		_, err = m.postSite(attemptCtx, m.deliveryClient, DeliveryPath, input, &candidate)
		cancel()
		if err == nil {
			*output = candidate
			return nil
		}
		if parent.Err() != nil || !retryableSiteSyncError(err) {
			return err
		}
		m.deliveryClient.CloseIdleConnections()
		if attempt+1 < len(targets) {
			slog.Warn("site upload retrying on next forwarding proxy", "node", m.cfg.ID,
				"failed_priority", target.priority, "next_priority", targets[attempt+1].priority, "error", err)
		}
	}
	return err
}

func (m *Manager) deliverOnce(parent context.Context) (bool, error) {
	store, ok := m.store.(DeliveryStore)
	if !ok {
		return false, nil
	}
	m.deliveryGate.Lock()
	events, err := m.store.Pending(parent, DeliveryBatch)
	m.deliveryGate.Unlock()
	if err != nil || len(events) == 0 {
		return false, err
	}
	// An oversized diagnostic must not permanently block smaller events behind
	// it. Preserve the payload locally for reconciliation; do not pretend it was
	// imported on the primary or release a rejected billing reservation.
	kept := events[:0]
	var oversized []Rejection
	for _, event := range events {
		if len(event.Payload) > maxSyncBody-4096 {
			oversized = append(oversized, Rejection{ID: event.ID, Reason: "event exceeds upload body limit; retained locally for reconciliation"})
		} else {
			kept = append(kept, event)
		}
	}
	if len(oversized) > 0 {
		if err := store.MarkDelivered(parent, DeliveryResponse{Rejected: oversized}); err != nil {
			return false, err
		}
	}
	events = kept
	if len(events) == 0 {
		return true, nil
	}
	input := SyncRequest{Protocol: ProtocolVersion, NodeID: m.cfg.ID, Schema: m.store.Schema(), Events: events}
	if contracts, ok := m.store.(ContractStore); ok {
		input.Schema = contracts.EventSchema()
	}
	if receipts, ok := m.store.(ReceiptStore); ok {
		input.ReplicaID = receipts.ReplicaID()
	}
	var out DeliveryResponse
	err = m.postDelivery(parent, &input, &out)
	if err != nil {
		return false, err
	}
	if out.Protocol != ProtocolVersion || out.NodeID != m.cfg.ID {
		return false, errors.New("invalid delivery response")
	}
	ids := make([]int64, len(input.Events))
	for i, e := range input.Events {
		ids[i] = e.ID
	}
	if err = validateReceipts(ids, out.Acknowledged, out.Rejected, true); err != nil {
		return false, err
	}
	if _, ok := m.store.(ReceiptStore); ok {
		expected := make(map[int64]string, len(input.Events))
		for _, event := range input.Events {
			expected[event.ID] = EventDigest(event)
		}
		if err = validateReceiptProofs(expected, out.ReceiptDigests, out.Acknowledged, out.Rejected); err != nil {
			return false, err
		}
	}
	return true, store.MarkDelivered(parent, out)
}

// Snapshot capture prevents NEW upload attempts until installation completes.
// Already in-flight uploads have durably marked IDs and can finish concurrently:
// their receipt and balance are either both visible to the snapshot or neither.
func (m *Manager) run(ctx context.Context) {
	ticker := time.NewTicker(SyncInterval)
	defer ticker.Stop()
	for {
		if err := m.syncOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("site synchronization failed; lease was not renewed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (m *Manager) runDelivery(ctx context.Context) {
	for ctx.Err() == nil {
		active := false
		if m.identityVerified.Load() {
			uploadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			var err error
			active, err = m.deliverOnce(uploadCtx)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("site upload delayed; policy refresh remains independent", "error", err)
			}
		}
		if !active {
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func encodeSiteResponse(c *gin.Context, output any) {
	raw, err := json.Marshal(output)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	if len(raw) > maxSyncBody {
		c.AbortWithStatus(http.StatusRequestEntityTooLarge)
		return
	}
	// Accept-Encoding in a response advertises accepted request codings.
	// Old clients advertise only gzip and can also read an identity response.
	c.Header("Accept-Encoding", siteEncodings)
	c.Header("Vary", "Accept-Encoding")
	accepted := strings.Join(c.Request.Header.Values("Accept-Encoding"), ",")
	zstdOK := acceptsCoding(accepted, "zstd")
	enc := bodycompression.Encoding(int64(len(raw)), zstdOK)
	packed := raw
	if enc != "" && acceptsCoding(accepted, enc) {
		packed, enc, err = bodycompression.Pack(c.Request.Context(), raw, zstdOK)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		if enc != "" {
			c.Header("Content-Encoding", enc)
		}
	}
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "application/json", packed)
}

func validateReceiptProofs(expected, received map[int64]string, accepted []int64, rejected []Rejection) error {
	check := func(id int64) error {
		if expected[id] == "" || received[id] != expected[id] {
			return errors.New("site receipt does not match the original event")
		}
		return nil
	}
	for _, id := range accepted {
		if err := check(id); err != nil {
			return err
		}
	}
	for _, r := range rejected {
		if err := check(r.ID); err != nil {
			return err
		}
	}
	return nil
}

// Site clients list their supported codings explicitly. A wildcard is not a
// capability announcement: only enable the new codec for a named peer.
const siteEncodings = "gzip, zstd"

func acceptsCoding(header, want string) bool {
	for item := range strings.SplitSeq(header, ",") {
		parts := strings.Split(item, ";")
		if !strings.EqualFold(strings.TrimSpace(parts[0]), want) {
			continue
		}
		for _, p := range parts[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
				return false
			}
			q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || !(q > 0 && q <= 1) {
				return false
			}
		}
		return true
	}
	return false
}
