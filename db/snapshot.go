package db

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/PelicanPlatform/classad/collections/wire"
)

// Snapshot / restore: a self-contained, compressed, optionally-encrypted backup of the
// whole DB. When encryption is on, a fresh random snapshot key seals the body and is
// itself wrapped by the DB backup key (the master's BackupInfo subkey, distinct from the
// live-data key); the master envelope is embedded so ANY pool key can restore -- even on
// another node -- without the source DB's live keys. The body is written as independently
// compressed+encrypted frames (a bounded batch of ads each), so snapshot/restore stream
// with bounded memory rather than buffering the whole DB.

// snapMagic opens a snapshot this build writes: 8 bytes, the last naming the format version.
//
// Version 2 holds each ad in the store's own self-contained record encoding (wire.EncodeInline),
// so every value the store holds comes back as it was. Version 1 (snapMagicV1) held old-ClassAd
// text, which cannot carry every string: one holding a newline did not survive it. A version-1
// snapshot still restores; see parseSnapshotV1Ad for what it can and cannot give back.
var (
	snapMagic   = []byte("CADBSNP2")
	snapMagicV1 = []byte("CADBSNP1")
)

// snapMagicPrefix is every snapshot magic but its version byte.
const snapMagicPrefix = "CADBSNP"

// The snapshot format versions. This build reads both and writes SnapshotFormatLatest unless told
// otherwise (SetSnapshotWriteVersion).
const (
	// SnapshotFormatV1 is the format of builds before version 2: each ad as old-ClassAd text. It
	// is LOSSY -- a string holding a newline, or ending in a backslash inside a list, nested ad or
	// expression, does not survive it; such an ad is refused when the snapshot is restored.
	SnapshotFormatV1 = 1
	// SnapshotFormatV2 holds each ad as a self-contained wire record; every value round-trips.
	SnapshotFormatV2 = 2
	// SnapshotFormatLatest is the format written by default.
	SnapshotFormatLatest = SnapshotFormatV2
)

// SetSnapshotWriteVersion sets the format this DB's snapshots are written in: SnapshotFormatLatest
// (or 0, the default), or SnapshotFormatV1 so that a build predating version 2 can read them. A
// build reads every format up to its own, so this governs only what is written.
//
// Pin SnapshotFormatV1 while builds older than version 2 may have to read this node's snapshots --
// during a rolling upgrade, a raft cluster whose followers restore the leader's snapshots, or ahead
// of a possible rollback -- and unpin it once every node runs a build that reads version 2. Version 1
// is lossy (see SnapshotFormatV1).
//
// A table opened through a Catalog shares the catalog's setting; see
// Catalog.SetSnapshotWriteVersion.
func (db *DB) SetSnapshotWriteVersion(v int) error {
	if err := checkSnapshotWriteVersion(v); err != nil {
		return err
	}
	db.snapVersion.Store(int32(v))
	return nil
}

// SetSnapshotWriteVersion sets the snapshot format every table of the catalog writes, through
// Catalog.Snapshot and each table's own Snapshot alike. See DB.SetSnapshotWriteVersion.
func (cat *Catalog) SetSnapshotWriteVersion(v int) error {
	if err := checkSnapshotWriteVersion(v); err != nil {
		return err
	}
	cat.snapVersion.Store(int32(v))
	return nil
}

func checkSnapshotWriteVersion(v int) error {
	if v != 0 && v != SnapshotFormatV1 && v != SnapshotFormatV2 {
		return fmt.Errorf("db: snapshot format %d is not one this build writes (%d or %d)",
			v, SnapshotFormatV1, SnapshotFormatV2)
	}
	return nil
}

// snapshotWriteVersion is the format a snapshot of this DB is written in now.
func (db *DB) snapshotWriteVersion() int {
	if v := int(db.snapVersion.Load()); v != 0 {
		return v
	}
	return SnapshotFormatLatest
}

const (
	snapFlagEncrypted = 1 << 0
	snapBatchAds      = 256 // ads per body frame
)

// package-level zstd codecs; EncodeAll/DecodeAll are safe for concurrent use.
var (
	snapZW, _ = zstd.NewWriter(nil)                                 //nolint:errcheck // no option here can be rejected
	snapZR, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(0)) //nolint:errcheck // ditto
)

// Snapshot writes a consistent backup of every ad to w. It holds the DB-wide lock shared,
// so it is consistent against writers without blocking other readers or snapshots.
func (db *DB) Snapshot(w io.Writer) error {
	_, err := db.SnapshotWithKey(w)
	return err
}

// SnapshotWithKey is Snapshot that also returns the per-backup (snapshot) key it minted --
// the finest-grained escrow key, which decrypts THIS backup only (unlike the backup key,
// which decrypts all of them). Returns nil when encryption is disabled.
func (db *DB) SnapshotWithKey(w io.Writer) ([]byte, error) {
	bw := bufio.NewWriter(w)
	snapKey, err := db.snapshotTo(bw)
	if err != nil {
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		return nil, err
	}
	return snapKey, nil
}

// snapshotTo writes one table's snapshot to bw WITHOUT flushing -- so a catalog snapshot
// can stream several tables through one shared writer. It takes the DB-wide lock shared.
func (db *DB) snapshotTo(bw *bufio.Writer) ([]byte, error) {
	return db.snapshotToVersion(bw, db.snapshotWriteVersion())
}

// snapshotToVersion is snapshotTo writing the given format version.
func (db *DB) snapshotToVersion(bw *bufio.Writer, version int) ([]byte, error) {
	db.snapMu.RLock()
	defer db.snapMu.RUnlock()

	magic := snapMagic
	if version == SnapshotFormatV1 {
		magic = snapMagicV1
	}
	if _, err := bw.Write(magic); err != nil {
		return nil, err
	}

	// Snapshot protection follows POOL KEYS, not the presence of a data key. Every database now has a
	// key (private attributes are always sealed), but without pool keys there is no envelope any key
	// could open -- a snapshot sealed under one would be unrestorable. An unprotected database's
	// snapshot is unprotected too, which is the same claim the database itself makes.
	enc := db.enc
	var flags byte
	if enc.protected() {
		flags |= snapFlagEncrypted
	}
	if err := bw.WriteByte(flags); err != nil {
		return nil, err
	}

	var snapKey []byte
	var snapAEAD *crypt.AEAD // snapKey's cipher, built once for every frame it seals
	if enc.protected() {
		// Embed the master envelope, then a fresh snapshot key wrapped by the backup key.
		rowsJSON, err := json.Marshal(enc.rows)
		if err != nil {
			return nil, err
		}
		if writeErr := writeChunk(bw, rowsJSON); writeErr != nil {
			return nil, writeErr
		}
		if snapKey, err = crypt.NewDEK(); err != nil {
			return nil, err
		}
		if snapAEAD, err = crypt.NewAEAD(snapKey); err != nil {
			return nil, err
		}
		nonce, wrapped, err := crypt.Seal(enc.backupKey, snapKey)
		if err != nil {
			return nil, err
		}
		if writeErr := writeChunk(bw, nonce); writeErr != nil {
			return nil, writeErr
		}
		if writeErr := writeChunk(bw, wrapped); writeErr != nil {
			return nil, writeErr
		}
	}

	// Body: frames of up to snapBatchAds ads, each zstd-compressed then (if keyed)
	// sealed. A frame is [uvarint adCount][chunk payload]; adCount 0 terminates.
	var batch []byte // accumulated plaintext for the current frame
	nInBatch := 0
	flush := func() error {
		if nInBatch == 0 {
			return nil
		}
		comp := snapZW.EncodeAll(batch, nil)
		payload := comp
		if snapAEAD != nil {
			nonce, ct, err := snapAEAD.Seal(comp)
			if err != nil {
				return err
			}
			payload = append(append([]byte{byte(len(nonce))}, nonce...), ct...)
		}
		if err := writeUvarint(bw, uint64(nInBatch)); err != nil {
			return err
		}
		if err := writeChunk(bw, payload); err != nil {
			return err
		}
		batch = batch[:0]
		nInBatch = 0
		return nil
	}

	var ferr error
	appendAd := func(key string, ad *classad.ClassAd) bool {
		batch = appendChunk(batch, []byte(key))
		if version == SnapshotFormatV1 {
			batch = appendChunk(batch, []byte(ad.MarshalOldWithPrivate()))
		} else {
			batch = appendChunk(batch, wire.EncodeInline(nil, ad.AST()))
		}
		nInBatch++
		if nInBatch >= snapBatchAds {
			ferr = flush()
			return ferr == nil
		}
		return true
	}
	db.c.ForEachAd(appendAd)
	if ferr != nil {
		return nil, ferr
	}
	// Internal system records are hidden from client scans (ForEachAd), but the backup
	// must still capture them so durable idempotency markers survive a snapshot/restore
	// cycle. They Put back through the normal write path on restore and stay hidden.
	db.c.ForEachSystemAd(appendAd)
	if ferr != nil {
		return nil, ferr
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := writeUvarint(bw, 0); err != nil { // end-of-body marker
		return nil, err
	}
	return snapKey, nil // caller flushes
}

// Truncate removes every ad from the DB, atomically against all writers (it takes the
// DB-wide lock exclusively). An ADMINISTRATOR- or DAEMON-level operation -- the first half
// of a restore, or a deliberate wipe.
func (db *DB) Truncate() {
	defer db.lockSnapExclusive()()
	db.c.Truncate()
	db.c.Reindex()
}

// SnapshotKeys carries any ONE level of the key hierarchy sufficient to decrypt a
// snapshot. A snapshot is decryptable with, in decreasing specificity: the per-backup
// SnapshotKey (seals the body directly), the BackupKey (unwraps the snapshot key), the
// MasterKey (derives the backup key), or PoolKeys (open the embedded master envelope).
// Restore uses the most specific field provided; all are optional (plain Restore uses the
// DB's own pool keys). This lets an operator escrow whichever level fits their recovery
// model and decrypt a backup even without the original pool keys or a running daemon.
type SnapshotKeys struct {
	SnapshotKey []byte
	BackupKey   []byte
	MasterKey   []byte
	PoolKeys    []KEK
}

// Restore replaces the entire DB with the contents of the snapshot in r. It holds the
// DB-wide lock exclusively: all writers are blocked and the truncate+reload is atomic.
//
// It is not atomic against its own failure. The header -- magic, format version and keys -- is
// checked before anything changes, but the body streams in after the store is emptied, so a frame
// that cannot be read, or a version-1 ad that cannot be read exactly, fails the restore with the
// ads before it loaded and the rest absent. Restore again from a good snapshot.
// An encrypted snapshot is opened with this DB's pool keys against the snapshot's embedded
// master envelope, so a snapshot taken by any DB sharing a pool key can be restored.
func (db *DB) Restore(r io.Reader) error { return db.restore(r, SnapshotKeys{}) }

// RestoreWithBackupKey is Restore using an explicitly-provided backup key (from BackupKey
// / the backup.key command) to unwrap the snapshot key, instead of the DB's pool keys.
// This recovers an encrypted backup independently of the pool keys -- the escrow path for
// disaster recovery when the original pool keys are unavailable.
func (db *DB) RestoreWithBackupKey(r io.Reader, backupKey []byte) error {
	return db.restore(r, SnapshotKeys{BackupKey: backupKey})
}

// RestoreWith is Restore using any level of the key hierarchy (see SnapshotKeys).
func (db *DB) RestoreWith(r io.Reader, keys SnapshotKeys) error { return db.restore(r, keys) }

// BackupKey returns a copy of the backup key -- the key that unwraps a snapshot's
// encryption, so an operator can escrow it and decrypt/restore backups without the pool
// keys. It is DISTINCT from the live-data key (it cannot decrypt the running store) and
// from the master. Returns nil when encryption is disabled.
func (db *DB) BackupKey() []byte {
	if !db.enc.protected() {
		return nil // no pool keys: nothing here is protected, so there is no backup key to hand out
	}
	return append([]byte(nil), db.enc.backupKey...)
}

func (db *DB) restore(r io.Reader, keys SnapshotKeys) error {
	return db.restoreFrom(bufio.NewReader(r), keys)
}

// restoreFrom reads exactly one table's snapshot from br (never over-reading past its
// end-of-body marker, since every read is byte-exact), so a catalog restore can read
// several table sections from one shared reader. It takes the DB-wide lock exclusively.
func (db *DB) restoreFrom(br *bufio.Reader, keys SnapshotKeys) error {
	defer db.lockSnapExclusive()()

	magic := make([]byte, len(snapMagic))
	if _, err := io.ReadFull(br, magic); err != nil {
		return fmt.Errorf("db: reading snapshot header: %w", err)
	}
	version := SnapshotFormatV2
	switch {
	case bytes.Equal(magic, snapMagic):
	case bytes.Equal(magic, snapMagicV1):
		version = SnapshotFormatV1
	case bytes.HasPrefix(magic, []byte(snapMagicPrefix)):
		// Checked before the store is emptied, so refusing a newer format changes nothing.
		return fmt.Errorf("db: snapshot format %q is newer than this build supports (it reads formats %d to %d)",
			magic[len(snapMagicPrefix):], SnapshotFormatV1, SnapshotFormatLatest)
	default:
		return fmt.Errorf("db: not a snapshot (bad magic)")
	}
	flags, err := br.ReadByte()
	if err != nil {
		return err
	}
	encrypted := flags&snapFlagEncrypted != 0

	var snapAEAD *crypt.AEAD // the snapshot key's cipher, built once for every frame it opens
	if encrypted {
		// Read the whole key header (envelope rows, then the backup-key-wrapped snapshot
		// key), then resolve the snapshot key from whichever key level was supplied.
		rowsJSON, err := readChunk(br)
		if err != nil {
			return err
		}
		nonce, err := readChunk(br)
		if err != nil {
			return err
		}
		wrapped, err := readChunk(br)
		if err != nil {
			return err
		}
		snapKey, err := db.deriveSnapKey(keys, rowsJSON, nonce, wrapped)
		if err != nil {
			return err
		}
		// Built before the store is emptied, so a snapshot key AES cannot use (a caller-supplied
		// SnapshotKey of the wrong length) fails the restore with the store intact.
		if snapAEAD, err = crypt.NewAEAD(snapKey); err != nil {
			return fmt.Errorf("db: snapshot key: %w", err)
		}
	}

	// Point of no return: empty the store, then load the frames. Under the exclusive
	// lock, no writer observes the intermediate empty state.
	db.c.Truncate()
	for {
		nAds, err := binary.ReadUvarint(br)
		if err != nil {
			return fmt.Errorf("db: reading snapshot frame: %w", err)
		}
		if nAds == 0 {
			break // end of body
		}
		payload, err := readChunk(br)
		if err != nil {
			return err
		}
		comp := payload
		if encrypted {
			if len(payload) < 1 || int(payload[0])+1 > len(payload) {
				return fmt.Errorf("db: malformed encrypted frame")
			}
			nl := int(payload[0])
			nonce, ct := payload[1:1+nl], payload[1+nl:]
			if comp, err = snapAEAD.Open(nonce, ct); err != nil {
				return fmt.Errorf("db: decrypting snapshot frame: %w", err)
			}
		}
		plain, err := snapZR.DecodeAll(comp, nil)
		if err != nil {
			return fmt.Errorf("db: decompressing snapshot frame: %w", err)
		}
		if err := db.loadFrame(plain, nAds, version); err != nil {
			return err
		}
	}
	db.c.Reindex() // rebuild indexes over the loaded ads
	return nil
}

// deriveSnapKey resolves the snapshot (per-backup) key from the most specific key level
// available in keys, falling back to this DB's own pool keys: SnapshotKey (used directly)
// > BackupKey (unwraps it) > MasterKey (derives the backup key) > PoolKeys / the DB's pool
// keys (open the embedded envelope for the master). rowsJSON is the embedded master
// envelope; nonce+wrapped is the backup-key-wrapped snapshot key.
func (db *DB) deriveSnapKey(keys SnapshotKeys, rowsJSON, nonce, wrapped []byte) ([]byte, error) {
	if keys.SnapshotKey != nil {
		return keys.SnapshotKey, nil // the per-backup key seals the body directly
	}
	backupKey := keys.BackupKey
	if backupKey == nil && keys.MasterKey != nil {
		bk, err := crypt.Subkey(keys.MasterKey, crypt.BackupInfo)
		if err != nil {
			return nil, err
		}
		backupKey = bk
	}
	if backupKey == nil {
		// Open the embedded master envelope with the supplied pool keys, or the DB's own.
		poolKeys := keys.PoolKeys
		if poolKeys == nil && db.enc.protected() {
			poolKeys = db.enc.poolKeys
		}
		if poolKeys == nil {
			return nil, fmt.Errorf("db: snapshot is encrypted but no key was provided and this database has none")
		}
		var rows []crypt.MasterKeyRow
		if err := json.Unmarshal(rowsJSON, &rows); err != nil {
			return nil, fmt.Errorf("db: parsing snapshot key envelope: %w", err)
		}
		master, err := crypt.OpenMaster(rows, poolKeys)
		if err != nil {
			return nil, fmt.Errorf("db: cannot open snapshot: %w", err)
		}
		if backupKey, err = crypt.Subkey(master, crypt.BackupInfo); err != nil {
			return nil, err
		}
	}
	snapKey, err := crypt.Open(backupKey, nonce, wrapped)
	if err != nil {
		return nil, fmt.Errorf("db: unwrapping snapshot key: %w", err)
	}
	return snapKey, nil
}

// loadFrame parses nAds (key, ad) pairs from a decompressed frame and inserts them: the ad as a
// self-contained wire record (version 2) or old-ClassAd text (version 1). It writes through the
// collection directly (not a DB transaction), so it does not re-enter the DB-wide lock Restore
// already holds; ads re-encode under the current encryption policy.
func (db *DB) loadFrame(plain []byte, nAds uint64, version int) error {
	rd := &chunkReader{b: plain}
	for i := uint64(0); i < nAds; i++ {
		key, ok := rd.chunk()
		if !ok {
			return fmt.Errorf("db: truncated snapshot frame (key %d/%d)", i, nAds)
		}
		body, ok := rd.chunk()
		if !ok {
			return fmt.Errorf("db: truncated snapshot frame (ad %d/%d)", i, nAds)
		}
		var ad *classad.ClassAd
		if version == SnapshotFormatV1 {
			var err error
			if ad, err = parseSnapshotV1Ad(string(body)); err != nil {
				return fmt.Errorf("db: parsing version-1 snapshot ad %q: %w", string(key), err)
			}
		} else {
			a, err := wire.DecodeInline(body)
			if err != nil {
				return fmt.Errorf("db: decoding snapshot ad %q: %w", string(key), err)
			}
			ad = classad.FromAST(a)
		}
		if err := db.c.Put(key, ad); err != nil {
			return fmt.Errorf("db: loading snapshot ad %q: %w", string(key), err)
		}
	}
	return nil
}

// --- length-prefixed chunk helpers ---

func writeUvarint(w *bufio.Writer, v uint64) error {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	_, err := w.Write(tmp[:n])
	return err
}

func writeChunk(w *bufio.Writer, b []byte) error {
	if err := writeUvarint(w, uint64(len(b))); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

func appendChunk(dst, b []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

// snapMaxChunk bounds a single length-prefixed chunk read from a snapshot, so a corrupt
// or hostile length cannot force a huge allocation.
const snapMaxChunk = 1 << 30 // 1 GiB

func readChunk(r *bufio.Reader) ([]byte, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, err
	}
	if n > snapMaxChunk {
		return nil, fmt.Errorf("db: snapshot chunk too large (%d bytes)", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

// chunkReader reads length-prefixed chunks from an in-memory frame.
type chunkReader struct {
	b   []byte
	pos int
}

func (r *chunkReader) chunk() ([]byte, bool) {
	n, w := binary.Uvarint(r.b[r.pos:])
	if w <= 0 {
		return nil, false
	}
	start := r.pos + w
	end := start + int(n)
	if end > len(r.b) {
		return nil, false
	}
	r.pos = end
	return r.b[start:end], true
}
