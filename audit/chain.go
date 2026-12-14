package audit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"strconv"
	"time"

	"github.com/open-ships/teleop"
)

// The first nine fields retain the v1 order for legacy hash verification.
type diskRecord struct {
	Version      int              `json:"version"`
	RecordType   string           `json:"record_type"`
	RecordedAt   time.Time        `json:"recorded_at"`
	Kind         teleop.EventKind `json:"kind,omitempty"`
	Header       *teleop.Header   `json:"header,omitempty"`
	Payload      json.RawMessage  `json:"payload,omitempty"`
	EventCount   uint64           `json:"event_count,omitempty"`
	PreviousHash string           `json:"previous_hash,omitempty"`
	Hash         string           `json:"hash,omitempty"`

	Chain         string `json:"chain,omitempty"`
	ControlSchema string `json:"control_schema,omitempty"`
	Durability    string `json:"durability,omitempty"`
	EncodingError string `json:"encoding_error,omitempty"`

	// Fields below are format version 3 and later.

	// Session binds the manifest to the controller session it describes, so a
	// signed manifest cannot be moved to another log.
	Session *teleop.SessionID `json:"session,omitempty"`
	// TreeSize and TreeRoot describe the Merkle tree over every record written
	// before this one. They appear on manifests, checkpoints, and footers.
	TreeSize uint64 `json:"tree_size"`
	TreeRoot string `json:"tree_root,omitempty"`
	// Signature covers the tree head together with this record's own hash, so
	// it can neither be replayed onto another record nor detached from the
	// history beneath it.
	Signature  string      `json:"signature,omitempty"`
	KeyID      string      `json:"key_id,omitempty"`
	PublicKey  string      `json:"public_key,omitempty"`
	Provenance *Provenance `json:"provenance,omitempty"`
	// Reason explains why a checkpoint was taken.
	Reason string `json:"reason,omitempty"`

	// provenanceRaw retains the exact authenticated wire representation during
	// verification. It is unset while recording, where Provenance is marshaled
	// directly into the hash input.
	provenanceRaw json.RawMessage
}

func recordHashV2(record diskRecord, chain string, key []byte) (string, error) {
	var digest hash.Hash
	switch chain {
	case chainSHA256:
		digest = sha256.New()
	case chainHMAC:
		if len(key) == 0 {
			return "", ErrAuthenticationRequired
		}
		digest = hmac.New(sha256.New, key)
	default:
		return "", fmt.Errorf("teleop/audit: unsupported chain %q", chain)
	}
	writeHashField(digest, []byte("teleop-audit-v2"))
	writeHashField(digest, []byte(fmt.Sprintf("%d", record.Version)))
	writeHashField(digest, []byte(record.RecordType))
	writeHashField(digest, []byte(record.RecordedAt.UTC().Format(time.RFC3339Nano)))
	writeHashField(digest, []byte(record.Kind))
	writeHashField(digest, record.Payload)
	writeHashField(digest, []byte(fmt.Sprintf("%d", record.EventCount)))
	writeHashField(digest, []byte(record.PreviousHash))
	writeHashField(digest, []byte(record.Chain))
	writeHashField(digest, []byte(record.ControlSchema))
	writeHashField(digest, []byte(record.Durability))
	writeHashField(digest, []byte(record.EncodingError))
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func newChainDigest(chain string, key []byte) (hash.Hash, error) {
	switch chain {
	case chainSHA256:
		return sha256.New(), nil
	case chainHMAC:
		if len(key) == 0 {
			return nil, ErrAuthenticationRequired
		}
		return hmac.New(sha256.New, key), nil
	default:
		return nil, fmt.Errorf("teleop/audit: unsupported chain %q", chain)
	}
}

// recordHashV3 covers every field except Hash and Signature. Signature is
// excluded because it is computed over the resulting hash; it is bound to the
// record through that hash rather than through the chain.
func recordHashV3(record diskRecord, chain string, key []byte) (string, error) {
	digest, err := newChainDigest(chain, key)
	if err != nil {
		return "", err
	}
	writeHashField(digest, []byte("teleop-audit-v3"))
	writeHashField(digest, []byte(strconv.Itoa(record.Version)))
	writeHashField(digest, []byte(record.RecordType))
	writeHashField(digest, []byte(record.RecordedAt.UTC().Format(time.RFC3339Nano)))
	writeHashField(digest, []byte(record.Kind))
	writeHashField(digest, record.Payload)
	writeHashField(digest, []byte(strconv.FormatUint(record.EventCount, 10)))
	writeHashField(digest, []byte(record.PreviousHash))
	writeHashField(digest, []byte(record.Chain))
	writeHashField(digest, []byte(record.ControlSchema))
	writeHashField(digest, []byte(record.Durability))
	writeHashField(digest, []byte(record.EncodingError))

	session := ""
	if record.Session != nil {
		session = record.Session.String()
	}
	writeHashField(digest, []byte(session))
	writeHashField(digest, []byte(strconv.FormatUint(record.TreeSize, 10)))
	writeHashField(digest, []byte(record.TreeRoot))
	writeHashField(digest, []byte(record.KeyID))
	writeHashField(digest, []byte(record.PublicKey))
	writeHashField(digest, []byte(record.Reason))

	var provenance []byte
	if record.provenanceRaw != nil {
		provenance = record.provenanceRaw
	} else if record.Provenance != nil {
		// encoding/json sorts map keys, so this encoding is deterministic.
		encoded, marshalErr := json.Marshal(record.Provenance)
		if marshalErr != nil {
			return "", fmt.Errorf("marshal provenance for hashing: %w", marshalErr)
		}
		provenance = encoded
	}
	writeHashField(digest, provenance)
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func writeHashField(digest hash.Hash, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = digest.Write(length[:])
	_, _ = digest.Write(value)
}

type v1Record struct {
	Version      int              `json:"version"`
	RecordType   string           `json:"record_type"`
	RecordedAt   time.Time        `json:"recorded_at"`
	Kind         teleop.EventKind `json:"kind,omitempty"`
	Header       teleop.Header    `json:"header,omitempty"`
	Payload      json.RawMessage  `json:"payload,omitempty"`
	EventCount   uint64           `json:"event_count,omitempty"`
	PreviousHash string           `json:"previous_hash,omitempty"`
	Hash         string           `json:"hash,omitempty"`
}

func recordHashV1(record diskRecord) (string, error) {
	legacy := v1Record{
		Version:      record.Version,
		RecordType:   record.RecordType,
		RecordedAt:   record.RecordedAt,
		Kind:         record.Kind,
		Payload:      record.Payload,
		EventCount:   record.EventCount,
		PreviousHash: record.PreviousHash,
	}
	if record.Header != nil {
		legacy.Header = *record.Header
	}
	encoded, err := json.Marshal(legacy)
	if err != nil {
		return "", fmt.Errorf("marshal v1 audit hash input: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
