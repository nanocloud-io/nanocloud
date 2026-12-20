package backup

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/nanocloud-io/nanocloud/internal/storage"
)

// readBounded reads the whole of one small object, refusing one longer than
// max: a destination others can write to may hold a file of any size.
func readBounded(ctx context.Context, d Destination, k ObjectKey, max int) ([]byte, error) {
	rc, err := d.Get(ctx, k)
	if err != nil {
		return nil, err
	}
	defer rc.Close() //nolint:errcheck // read side; nothing to act on
	data, err := io.ReadAll(io.LimitReader(rc, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > max {
		return nil, fmt.Errorf("%w (a file is larger than it can be)", ErrBadSignature)
	}
	return data, nil
}

// readSigned reads one backup's manifest and signature from d and checks them
// against pub. ErrNotFound means there is no manifest, so no backup; a missing
// or wrong signature is ErrBadSignature, and nothing unsigned is parsed.
func readSigned(ctx context.Context, d Destination, pub ed25519.PublicKey, box, kind, name, id string) (Manifest, error) {
	mk, err := NewKey(box, kind, name, id, "manifest.json")
	if err != nil {
		return Manifest{}, err
	}
	sk, err := NewKey(box, kind, name, id, SigFile)
	if err != nil {
		return Manifest{}, err
	}
	man, err := readBounded(ctx, d, mk, maxManifest)
	if err != nil {
		return Manifest{}, err
	}
	sig, err := readBounded(ctx, d, sk, ed25519.SignatureSize)
	if errors.Is(err, ErrNotFound) {
		err = ErrBadSignature
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return Manifest{}, cerr
		}
		return Manifest{}, fmt.Errorf("%w (the signature could not be read)", ErrBadSignature)
	}
	path, _ := mk.Path() //nolint:errcheck // built by NewKey
	return Check(pub, man, sig, path)
}

// runVerify tests the restore of a backup that already exists: it checks the
// manifest's signature and the dump's checksum, then runs the same drill a new
// backup gets and replaces the backup's verify.json with what it found.
func (r *Runner) runVerify(j *job) (err error) {
	ctx, d, id := j.ctx, j.req.Dest, j.req.VerifyID
	st, err := r.cfg.Store.Load()
	if err != nil {
		return err
	}
	r.red.Seed(st)
	pub, err := r.cfg.Store.PublicKey()
	if err != nil {
		return err
	}
	box := r.cfg.Store.BoxID()
	m, err := readSigned(ctx, d, pub, box, j.Kind, j.Subject, id)
	if err != nil {
		return err
	}
	if len(m.Files) != 1 || m.Spec.ServiceSpec == nil {
		return errors.New("this backup's record is not one a test restore can use")
	}
	file := m.Files[0]
	if file.Encrypted {
		return errors.New("an encrypted backup cannot be tested yet")
	}
	key, err := NewKey(box, j.Kind, j.Subject, id, file.Name)
	if err != nil {
		return err
	}

	dir := filepath.Join(r.cfg.StagingDir, j.ID)
	if err = r.setInflight(j, StepVerify, r.cfg.Now(), dir); err != nil {
		return err
	}
	defer func() {
		cerr := os.RemoveAll(dir)
		if cerr == nil {
			cerr = r.clearInflight(j)
		}
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup failed: %w", cerr))
		}
	}()

	r.setStep(j, StepFetch)
	if err = os.MkdirAll(dir, storage.DirMode); err != nil {
		return err
	}
	staged := filepath.Join(dir, "dump.partial")
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	serr := Stage(func() (io.ReadCloser, error) { return d.Get(ctx, key) }, progress{f, j}, file)
	if err = errors.Join(serr, f.Close()); err != nil {
		return err
	}

	r.setStep(j, StepVerify)
	info := DumpInfo{File: file.Name, Spec: *m.Spec.ServiceSpec, Counts: m.Counts}
	v, err := r.drill(ctx, j, info, staged)
	if err != nil {
		return err
	}
	r.setVerify(j, v.Result)
	if err = r.storeVerify(ctx, j, id, v); err != nil {
		return fmt.Errorf("the test restore finished but its result could not be stored: %w", err)
	}
	if v.Result == VerifyFailed {
		return fmt.Errorf("the backup failed its test restore: %s", v.Reason)
	}
	return nil
}
