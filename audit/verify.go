package audit

import (
	"bufio"
	"crypto/ed25519"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/open-ships/teleop"
	"github.com/open-ships/teleop/internal/eventorder"
)

// Record is the decoded, implementation-neutral representation of a verified
// event record.
type Record struct {
	// Version is the audit wire-format version.
	Version int
	// RecordedAt is when the recorder persisted the event.
	RecordedAt time.Time
	// Kind and Header identify the persisted event.
	Kind   teleop.EventKind
	Header teleop.Header
	// Payload is an isolated copy of the original event JSON.
	Payload json.RawMessage
	// PreviousHash and Hash are the encoded chain links.
	PreviousHash string
	Hash         string
	// EncodingError explains why Payload contains only the event header.
	EncodingError string
}

// Verification describes what was actually verified.
type Verification struct {
	// MatchedWitnesses counts independently supplied checkpoints matched to
	// exact authenticated records in this file. It does not authenticate the
	// witness's custody or receipt time; those come from the trusted collection.
	MatchedWitnesses uint64
	WitnessedEvents  uint64
	// WitnessedTreeSize includes the matched head record itself.
	WitnessedTreeSize uint64
	// Version is the stream's wire-format version.
	Version int
	// Chain names the integrity mechanism declared by the manifest.
	Chain string
	// Integrity reports a successfully verified SHA-256 or HMAC chain.
	Integrity bool
	// Authenticated reports a successfully verified HMAC chain.
	Authenticated bool
	// Complete reports that a valid footer terminated the stream.
	Complete bool
	// EventCount is the number of event records read.
	EventCount uint64
	// Durability is the recorder policy declared by the manifest.
	Durability string

	// Signed reports that every record read is covered by a tree head verified
	// against the public key the log itself declares. On its own this shows
	// internal consistency, not identity: a forger who replaces the whole log
	// can also replace the declared key.
	Signed bool
	// Trusted reports that every record read is covered by a tree head verified
	// against a key the caller supplied out of band. This is the property that
	// carries evidentiary weight.
	Trusted bool
	// SignedTreeSize is the number of leading records covered by the latest
	// tree head verified against the log's declared key.
	SignedTreeSize uint64
	// TrustedTreeSize is the number of leading records covered by the latest
	// tree head verified against PublicKey from VerifyOptions.
	TrustedTreeSize uint64
	// KeyID and PublicKey identify the declared signing key.
	KeyID     string
	PublicKey ed25519.PublicKey

	// TreeSize and TreeRoot are the Merkle head over every record read.
	TreeSize uint64
	TreeRoot []byte
	// Checkpoints counts verified intermediate tree heads.
	Checkpoints uint64

	// Provenance is the recorded build, host, and configuration context.
	Provenance *Provenance
	// Session is the controller session the log describes.
	Session teleop.SessionID
}

// VerifyOptions configures streaming verification.
type VerifyOptions struct {
	// Witnesses must be collected independently of the evidence producer.
	// Each must occur exactly in the verified file; a valid but truncated or
	// forked signed history is rejected. PublicKey is mandatory when supplied.
	Witnesses []Checkpoint
	// RequireWitness refuses verification without any retained checkpoints.
	RequireWitness bool
	// RequireFooter rejects an interrupted or still-open stream.
	RequireFooter bool
	// RejectTornTail rejects an unterminated final line even when the
	// footer is optional. Leave it false to recover a complete prefix.
	RejectTornTail bool
	// AllowUnverified permits a stream that explicitly declares no hash chain.
	AllowUnverified bool
	// RequireAuthentication rejects non-HMAC chains.
	RequireAuthentication bool
	// HMACKey authenticates an HMAC-SHA-256 chain.
	HMACKey []byte

	// PublicKey is the signing key the verifier trusts. Setting it requires a
	// version 3 signed stream, makes RequireSignature implicit, and withholds
	// events from consume until a signed tree head covers them.
	PublicKey ed25519.PublicKey
	// RequireSignature requires every returned or consumed event to be covered
	// by a version 3 signed tree head. Without PublicKey, the key declared by the
	// log proves internal consistency but not signer identity.
	RequireSignature bool
	// MaxPendingBytes bounds encoded event data withheld from consume while
	// waiting for a required signed tree head. Zero selects
	// DefaultMaxPendingBytes. Increase it only when a valid recorder is
	// intentionally configured with larger gaps between checkpoints.
	MaxPendingBytes uint64
}

// ReadAll decodes and verifies a complete, hash-chained stream. It establishes
// integrity, not signer identity; use ReadTrusted or ReadAuthenticated when
// authenticity is required.
func ReadAll(reader io.Reader) ([]Record, error) {
	records, _, err := Read(reader, VerifyOptions{RequireFooter: true})
	return records, err
}

// ReadAuthenticated verifies a complete HMAC stream with key. The caller must
// obtain and protect key outside the log.
func ReadAuthenticated(reader io.Reader, key []byte) ([]Record, Verification, error) {
	return Read(reader, VerifyOptions{
		RequireFooter:         true,
		RequireAuthentication: true,
		HMACKey:               key,
	})
}

// ReadTrusted verifies a complete version 3 stream against a public key
// obtained outside the log. It rejects unsigned records, unsigned tails,
// legacy formats, missing footers, and a self-declared replacement key.
// Streams created with both WithSigner and WithHMAC must instead use Read with
// both VerifyOptions.PublicKey and VerifyOptions.HMACKey.
func ReadTrusted(
	reader io.Reader,
	public ed25519.PublicKey,
) ([]Record, Verification, error) {
	if len(public) != ed25519.PublicKeySize {
		return nil, Verification{}, fmt.Errorf(
			"%w: trusted public key is %d bytes",
			ErrSignature,
			len(public),
		)
	}
	records, verification, err := Read(reader, VerifyOptions{
		RequireFooter:    true,
		RequireSignature: true,
		PublicKey:        append(ed25519.PublicKey(nil), public...),
	})
	if err != nil {
		return nil, verification, err
	}
	return records, verification, nil
}

// ReadPartial verifies all complete records and permits a missing or torn
// footer. Valid integrity-chained prefix records are retained when a later
// record is invalid. It does not require signature coverage.
func ReadPartial(reader io.Reader) ([]Record, error) {
	records, _, err := Read(reader, VerifyOptions{})
	return records, err
}

// Read verifies reader and accumulates the event records accepted under
// options. On error, callers must use only the returned prefix whose security
// properties are explicitly reported by Verification.
func Read(reader io.Reader, options VerifyOptions) ([]Record, Verification, error) {
	records := make([]Record, 0)
	verification, err := Verify(reader, options, func(record Record) error {
		records = append(records, record)
		return nil
	})
	return records, verification, err
}

// Verify checks a stream incrementally and invokes consume for each accepted
// event. When signature verification is required, events are buffered until a
// verified tree head covers them; an unsigned tail is never passed to consume.
// Without signature requirements, consume receives integrity-checked events as
// they are read.
func Verify(
	reader io.Reader,
	options VerifyOptions,
	consume func(Record) error,
) (Verification, error) {
	witnesses, err := prepareWitnessVerification(options)
	if err != nil {
		return Verification{}, err
	}
	signatureRequired := options.RequireSignature || len(options.PublicKey) > 0
	if len(options.PublicKey) > 0 && len(options.PublicKey) != ed25519.PublicKeySize {
		return Verification{}, fmt.Errorf(
			"%w: trusted public key is %d bytes",
			ErrSignature,
			len(options.PublicKey),
		)
	}
	options.HMACKey = append([]byte(nil), options.HMACKey...)
	defer clear(options.HMACKey)
	options.PublicKey = append(ed25519.PublicKey(nil), options.PublicKey...)
	maxPendingBytes := options.MaxPendingBytes
	if maxPendingBytes == 0 {
		maxPendingBytes = DefaultMaxPendingBytes
	}
	buffered := bufio.NewReaderSize(reader, 64*1024)
	var (
		verification   Verification
		previous       string
		lineNumber     int
		footer         bool
		legacy         bool
		published      = eventorder.New(teleop.MaxEventStreamsPerSession)
		session        *teleop.SessionID
		tree           Tree
		trusted        ed25519.PublicKey
		headSession    teleop.SessionID
		headSessionSet bool
		signedThrough  uint64
		trustedThrough uint64
		pending        []Record
		pendingBytes   uint64
	)
	updateCoverage := func() {
		verification.SignedTreeSize = signedThrough
		verification.TrustedTreeSize = trustedThrough
		verification.Signed = tree.Size() > 0 && signedThrough == tree.Size()
		verification.Trusted = tree.Size() > 0 &&
			len(options.PublicKey) > 0 &&
			trustedThrough == tree.Size()
	}
	releasePending := func() error {
		for _, record := range pending {
			if consume != nil {
				if err := consume(record); err != nil {
					return err
				}
			}
		}
		clear(pending)
		pending = pending[:0]
		pendingBytes = 0
		return nil
	}
	for {
		line, complete, err := nextLine(buffered)
		if err != nil && !errors.Is(err, io.EOF) {
			return verification, fmt.Errorf("read audit log: %w", err)
		}
		if len(line) == 0 && errors.Is(err, io.EOF) {
			break
		}
		lineNumber++
		if !complete {
			if options.RequireFooter || options.RejectTornTail {
				return verification, fmt.Errorf("%w: torn audit line %d", ErrIncomplete, lineNumber)
			}
			break
		}
		disk, decodeErr := decodeDiskRecord(line)
		if decodeErr != nil {
			return verification, fmt.Errorf("decode audit line %d: %w", lineNumber, decodeErr)
		}
		if disk.Version < 1 || disk.Version > FormatVersion {
			return verification, fmt.Errorf(
				"audit line %d: unsupported version %d (supported 1-%d)",
				lineNumber,
				disk.Version,
				FormatVersion,
			)
		}
		if lineNumber == 1 {
			verification.Version = disk.Version
			if signatureRequired && disk.Version < 3 {
				return verification, fmt.Errorf(
					"%w: format version %d cannot carry signed tree heads",
					ErrSignatureRequired,
					disk.Version,
				)
			}
			legacy = disk.Version == 1
			if legacy {
				verification.Chain = chainSHA256
			} else {
				if disk.RecordType != "manifest" {
					return verification, fmt.Errorf("audit line 1: manifest is required")
				}
				if disk.ControlSchema != ControlSchemaVersion {
					return verification, fmt.Errorf(
						"audit line 1: unsupported control schema %q",
						disk.ControlSchema,
					)
				}
				verification.Chain = disk.Chain
				verification.Durability = disk.Durability
				verification.Provenance = disk.Provenance
				if disk.Session != nil {
					headSession = *disk.Session
					if headSession == (teleop.SessionID{}) {
						return verification, fmt.Errorf(
							"%w: audit line 1 declares a zero controller session",
							ErrSessionRequired,
						)
					}
					headSessionSet = true
					verification.Session = headSession
				}
				if disk.PublicKey != "" {
					public, keyErr := decodePublicKey(disk.PublicKey)
					if keyErr != nil {
						return verification, fmt.Errorf("audit line 1: %w", keyErr)
					}
					if disk.KeyID == "" || disk.KeyID != KeyID(public) {
						return verification, fmt.Errorf(
							"%w: audit line 1 key identifier does not match its public key",
							ErrUntrustedKey,
						)
					}
					verification.PublicKey = public
					verification.KeyID = disk.KeyID
				} else if disk.KeyID != "" {
					return verification, fmt.Errorf(
						"%w: audit line 1 declares a key identifier without a public key",
						ErrUntrustedKey,
					)
				}
			}
			if options.RequireAuthentication && verification.Chain != chainHMAC {
				return verification, ErrUnauthenticated
			}
			if verification.Chain == chainNone && !options.AllowUnverified {
				return verification, ErrUnverified
			}
			if verification.Chain == chainHMAC && len(options.HMACKey) == 0 {
				return verification, ErrAuthenticationRequired
			}
			// A key the log declares about itself proves only internal
			// consistency. A key the caller supplies is what makes the
			// signature evidence, so a mismatch is fatal rather than ignored.
			if len(options.PublicKey) > 0 {
				if verification.PublicKey == nil {
					return verification, fmt.Errorf(
						"%w: log declares no signing key",
						ErrSignatureRequired,
					)
				}
				if !verification.PublicKey.Equal(options.PublicKey) {
					return verification, ErrUntrustedKey
				}
				trusted = options.PublicKey
			} else if verification.PublicKey != nil {
				trusted = verification.PublicKey
			}
			if verification.PublicKey != nil && verification.Chain == chainNone {
				return verification, fmt.Errorf(
					"%w: a signed stream requires an integrity chain",
					ErrSignature,
				)
			}
			if signatureRequired && trusted == nil {
				return verification, ErrSignatureRequired
			}
		} else if disk.Version != verification.Version {
			return verification, fmt.Errorf("audit line %d: version changed within stream", lineNumber)
		}
		if footer {
			return verification, fmt.Errorf("audit line %d: data follows footer", lineNumber)
		}

		if verification.Chain != chainNone {
			if disk.Hash == "" {
				return verification, fmt.Errorf("audit line %d: required hash is missing", lineNumber)
			}
			if disk.PreviousHash != previous {
				return verification, fmt.Errorf("audit line %d: hash chain is discontinuous", lineNumber)
			}
			var expected string
			var hashErr error
			switch {
			case legacy:
				expected, hashErr = recordHashV1(disk)
			case disk.Version == 2:
				expected, hashErr = recordHashV2(
					disk,
					verification.Chain,
					options.HMACKey,
				)
			default:
				expected, hashErr = recordHashV3(
					disk,
					verification.Chain,
					options.HMACKey,
				)
			}
			if hashErr != nil {
				return verification, hashErr
			}
			if !hmac.Equal([]byte(disk.Hash), []byte(expected)) {
				return verification, fmt.Errorf("audit line %d: hash mismatch", lineNumber)
			}
			previous = disk.Hash
		} else if disk.Hash != "" || disk.PreviousHash != "" {
			return verification, fmt.Errorf("audit line %d: unchained manifest contains hashes", lineNumber)
		}

		// Manifests, checkpoints, and footers assert a Merkle head over
		// everything before them. Checking it here, before this record joins
		// the tree, is what detects a log whose prefix was rewritten or whose
		// middle records were removed.
		head := disk.RecordType != "event"
		headVerified := false
		if head && disk.Version >= 3 && trusted == nil && disk.Signature != "" {
			return verification, fmt.Errorf(
				"%w: %s at audit line %d has a signature but no declared public key",
				ErrSignature,
				disk.RecordType,
				lineNumber,
			)
		}
		if head && disk.Version >= 3 && verification.Chain != chainNone {
			if disk.TreeSize != tree.Size() {
				return verification, fmt.Errorf(
					"%w: audit line %d claims tree size %d over %d records",
					ErrTreeMismatch,
					lineNumber,
					disk.TreeSize,
					tree.Size(),
				)
			}
			if disk.TreeRoot != hex.EncodeToString(tree.Root()) {
				return verification, fmt.Errorf(
					"%w: audit line %d root does not cover the preceding records",
					ErrTreeMismatch,
					lineNumber,
				)
			}
			if trusted != nil {
				if disk.Signature == "" {
					return verification, fmt.Errorf(
						"%w: unsigned %s at audit line %d",
						ErrSignatureRequired,
						disk.RecordType,
						lineNumber,
					)
				}
				root, decodeErr := hex.DecodeString(disk.TreeRoot)
				if decodeErr != nil {
					return verification, fmt.Errorf(
						"audit line %d: decode tree root: %w",
						lineNumber,
						decodeErr,
					)
				}
				signed := TreeHead{
					Version:    disk.Version,
					RecordType: disk.RecordType,
					Session:    headSession,
					Size:       disk.TreeSize,
					Root:       root,
					ChainHead:  disk.Hash,
					EventCount: disk.EventCount,
					RecordedAt: disk.RecordedAt,
				}
				if sigErr := VerifyTreeHead(trusted, signed, disk.Signature); sigErr != nil {
					return verification, fmt.Errorf("audit line %d: %w", lineNumber, sigErr)
				}
				headVerified = true
				signedThrough = tree.Size() + 1
				if len(options.PublicKey) > 0 {
					trustedThrough = tree.Size() + 1
				}
			}
		}
		if witness, ok := witnesses[tree.Size()]; ok {
			if !headVerified || !witnessMatchesRecord(witness, disk, headSession) {
				return verification, fmt.Errorf("%w: checkpoint at record %d", ErrWitnessMismatch, tree.Size())
			}
			verification.MatchedWitnesses++
			verification.WitnessedEvents = max(verification.WitnessedEvents, witness.EventCount)
			verification.WitnessedTreeSize = max(verification.WitnessedTreeSize, tree.Size()+1)
			delete(witnesses, tree.Size())
		}
		if disk.Version >= 3 && verification.Chain != chainNone {
			raw, decodeErr := hex.DecodeString(disk.Hash)
			if decodeErr != nil {
				return verification, fmt.Errorf(
					"audit line %d: decode record hash: %w",
					lineNumber,
					decodeErr,
				)
			}
			tree.Append(HashLeaf(raw))
			verification.TreeSize = tree.Size()
			updateCoverage()
		}

		switch disk.RecordType {
		case "manifest":
			if legacy || lineNumber != 1 {
				return verification, fmt.Errorf("audit line %d: misplaced manifest", lineNumber)
			}
			if signatureRequired && headVerified {
				if err := releasePending(); err != nil {
					return verification, err
				}
			}
			continue
		case "checkpoint":
			if disk.Version < 3 {
				return verification, fmt.Errorf(
					"audit line %d: checkpoint requires format version 3",
					lineNumber,
				)
			}
			if disk.EventCount != verification.EventCount {
				return verification, fmt.Errorf(
					"audit line %d: checkpoint count %d does not match %d events",
					lineNumber,
					disk.EventCount,
					verification.EventCount,
				)
			}
			verification.Checkpoints++
			if signatureRequired && headVerified {
				if err := releasePending(); err != nil {
					return verification, err
				}
			}
			continue
		case "footer":
			if disk.EventCount != verification.EventCount {
				return verification, fmt.Errorf(
					"audit line %d: footer count %d does not match %d events",
					lineNumber,
					disk.EventCount,
					verification.EventCount,
				)
			}
			footer = true
			if signatureRequired && headVerified {
				if err := releasePending(); err != nil {
					return verification, err
				}
			}
			continue
		case "event":
		default:
			return verification, fmt.Errorf(
				"audit line %d: unknown record type %q",
				lineNumber,
				disk.RecordType,
			)
		}
		if disk.Kind == "" {
			return verification, fmt.Errorf("audit line %d: event kind is empty", lineNumber)
		}

		header, headerErr := eventHeader(disk)
		if headerErr != nil {
			return verification, fmt.Errorf("audit line %d: %w", lineNumber, headerErr)
		}
		if disk.Version >= 3 {
			if !headSessionSet {
				return verification, fmt.Errorf(
					"%w: audit line 1 does not bind a controller session",
					ErrSessionRequired,
				)
			}
			if header.ID.Session != headSession {
				return verification, fmt.Errorf(
					"audit line %d: event session does not match manifest",
					lineNumber,
				)
			}
		}
		if session == nil {
			value := header.ID.Session
			session = &value
			if verification.Session == (teleop.SessionID{}) {
				verification.Session = value
			}
		} else if header.ID.Session != *session {
			return verification, fmt.Errorf("audit line %d: session changed within stream", lineNumber)
		}
		if header.ID.Stream == "" || header.ID.Sequence == 0 {
			return verification, fmt.Errorf("audit line %d: invalid event ID", lineNumber)
		}
		wantSequence := published.Expected(header.ID.Stream)
		if wantSequence == 0 {
			return verification, fmt.Errorf(
				"audit line %d: event stream limit %d reached or stream %q exhausted",
				lineNumber,
				teleop.MaxEventStreamsPerSession,
				header.ID.Stream,
			)
		}
		if header.ID.Sequence != wantSequence {
			return verification, fmt.Errorf(
				"audit line %d: stream %q sequence %d follows %d",
				lineNumber,
				header.ID.Stream,
				header.ID.Sequence,
				published.Through(header.ID.Stream),
			)
		}
		for _, cause := range header.Causes {
			if cause.Session != header.ID.Session ||
				!published.Contains(cause.Stream, cause.Sequence) {
				return verification, fmt.Errorf(
					"audit line %d: cause %v does not precede event",
					lineNumber,
					cause,
				)
			}
		}
		if !published.Advance(header.ID.Stream, header.ID.Sequence) {
			return verification, fmt.Errorf(
				"audit line %d: event order changed during verification",
				lineNumber,
			)
		}
		verification.EventCount++
		encodingError := ""
		if disk.Version >= 2 {
			encodingError = disk.EncodingError
		}
		record := Record{
			Version:       disk.Version,
			RecordedAt:    disk.RecordedAt,
			Kind:          disk.Kind,
			Header:        header,
			Payload:       disk.Payload, // RawMessage.UnmarshalJSON owns this copy.
			PreviousHash:  disk.PreviousHash,
			Hash:          disk.Hash,
			EncodingError: encodingError,
		}
		if signatureRequired {
			if consume != nil {
				recordBytes := uint64(len(line))
				if recordBytes > maxPendingBytes ||
					pendingBytes > maxPendingBytes-recordBytes {
					return verification, fmt.Errorf(
						"%w: more than %d bytes await a signed tree head",
						ErrPendingLimit,
						maxPendingBytes,
					)
				}
				pendingBytes += recordBytes
				pending = append(pending, record)
			}
		} else if consume != nil {
			if consumeErr := consume(record); consumeErr != nil {
				return verification, consumeErr
			}
		}
	}
	if verification.Version == 0 {
		return verification, errors.New("audit log is empty")
	}
	if options.RequireFooter && !footer {
		return verification, fmt.Errorf("%w: footer is missing", ErrIncomplete)
	}
	verification.Complete = footer
	verification.Integrity = verification.Chain == chainSHA256 ||
		verification.Chain == chainHMAC
	verification.Authenticated = verification.Chain == chainHMAC
	verification.TreeSize = tree.Size()
	verification.TreeRoot = tree.Root()
	updateCoverage()
	if signatureRequired && !verification.Signed {
		return verification, fmt.Errorf(
			"%w: %d trailing record(s) are not covered by a signed tree head",
			ErrSignatureRequired,
			tree.Size()-signedThrough,
		)
	}
	if len(witnesses) > 0 {
		return verification, fmt.Errorf("%w: %d retained checkpoints are absent from the file", ErrWitnessMismatch, len(witnesses))
	}
	return verification, nil
}

// nextLine returns a view valid until the next read. Multi-buffer records
// need a copy because ReadSlice reuses the reader buffer.
func nextLine(reader *bufio.Reader) ([]byte, bool, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > MaxRecordSize {
			return nil, false, ErrRecordTooLarge
		}
		if line == nil && err == nil {
			return fragment[:len(fragment)-1], true, nil
		}
		line = append(line, fragment...)
		switch {
		case err == nil:
			return line[:len(line)-1], true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return line, false, io.EOF
		default:
			return line, false, err
		}
	}
}

func eventHeader(record diskRecord) (teleop.Header, error) {
	if record.Version == 1 && record.Header != nil {
		return record.Header.Clone(), nil
	}
	var envelope struct {
		Header teleop.Header `json:"header"`
	}
	if err := json.Unmarshal(record.Payload, &envelope); err != nil {
		return teleop.Header{}, fmt.Errorf("decode event header: %w", err)
	}
	return envelope.Header, nil
}
