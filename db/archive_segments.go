package db

// Reading an archive table's segment files with the catalog closed, for a tool that decides by its
// own record identity which of them to set aside (collections.QuarantineSegments).

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/PelicanPlatform/classad/collections"
)

// ArchiveDir returns the directory holding archive table name of the catalog rooted at cfg.Dir --
// the store collections.QuarantineSegments and collections.RestoreQuarantined take. It only reads:
// the archive must exist, with the config file its creation writes.
func ArchiveDir(cfg CatalogConfig, name string) (string, error) {
	dir, _, err := archiveDirConfig(cfg, name)
	return dir, err
}

// archiveDirConfig is ArchiveDir, also returning the config the archive was created with.
func archiveDirConfig(cfg CatalogConfig, name string) (string, ArchiveConfig, error) {
	if cfg.Dir == "" {
		return "", ArchiveConfig{}, errors.New("db: an in-memory catalog has no archive directories")
	}
	if !ValidTableName(name) {
		return "", ArchiveConfig{}, fmt.Errorf("db: invalid archive name %q", name)
	}
	dir := filepath.Join(cfg.Dir, archivesSubdir, name)
	if _, err := os.Stat(dir); err != nil {
		return "", ArchiveConfig{}, fmt.Errorf("db: archive %q: %w", name, err)
	}
	acfg, exists, ok := readConfigFile[ArchiveConfig](dir, archiveConfigFile)
	if !exists || !ok {
		return "", ArchiveConfig{}, fmt.Errorf("db: %s holds no archive (no readable %s)", dir, archiveConfigFile)
	}
	return dir, acfg, nil
}

// ScanArchiveSegments reads every segment file of archive table name with the catalog closed,
// calling fn as collections.ScanSegments does: once per segment with a nil record, then once per
// record. The records are decoded with the options OpenCatalogConfig opens the archive with -- its
// saved config, the catalog's base codec, and the data key of its directory recovered with
// cfg.PoolKeys -- so a sealed value comes back opened. cfg is the CatalogConfig the database is
// opened with; Dir, PoolKeys and EncryptedAttrs are read.
//
// Nothing is written: the key is recovered from what is on file and never minted or rewrapped, and
// the segments are mapped read-only. Neither this package nor collections takes a lock on a database
// directory, so the caller must make sure no process has the catalog open, holding whatever lock the
// daemon serving it takes.
func ScanArchiveSegments(cfg CatalogConfig, name string, fn func(collections.SegmentInfo, *collections.SegmentRecord) error) error {
	dir, acfg, err := archiveDirConfig(cfg, name)
	if err != nil {
		return err
	}
	opts, err := archiveScanOptions(dir, acfg, &archiveSealing{poolKeys: cfg.PoolKeys, encAttrs: cfg.EncryptedAttrs})
	if err != nil {
		return err
	}
	return collections.ScanArchiveSegments(opts, fn)
}

// archiveScanOptions is openArchiveTable's choice of options for the archive at dir, saved with cfg,
// in a catalog sealing with seal, made without writing: the encryption state is recovered read-only.
func archiveScanOptions(dir string, cfg ArchiveConfig, seal *archiveSealing) (collections.ArchiveOptions, error) {
	enc, err := readCrypto(dir, seal.poolKeys)
	if err != nil {
		return collections.ArchiveOptions{}, err
	}
	encAttrs := cfg.EncryptedAttrs
	if len(encAttrs) == 0 {
		encAttrs = seal.encAttrs
	}
	opts, _, err := archiveStoreOptions(dir, cfg, enc, encAttrs)
	return opts, err
}
