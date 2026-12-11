package backup

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// SigFile is the signature written beside manifest.json, before it: the
// manifest is the completeness marker, so a crash between the two leaves an
// unfinished backup rather than an unsigned one.
const SigFile = "manifest.sig"

const signingKeyName = "signing"

var (
	// ErrBadSignature covers a changed manifest, one signed by another box,
	// and a signed one found in the wrong folder; the user gets one sentence
	// for all three because none is safe to restore.
	ErrBadSignature = errors.New("backup: this backup's manifest isn't signed by this box, or was changed after it was written. Nano Cloud won't restore it")
	// ErrDamaged means a file's bytes are not the ones the manifest names.
	ErrDamaged = errors.New("backup: this backup is damaged")
)

// manifest.sig holds only the raw 64-byte signature, and the verifier brings
// the key: this box's own public key, never one read from the backup. A key
// carried inside the folder would let whoever can write the share sign for
// themselves, and a manifest from another box then simply fails to verify.

// signingKey returns this box's private key, creating it on first use. A
// stored key of the wrong size is an error, not a prompt to replace it: that
// would orphan every backup already written.
func (s *Store) signingKey() (ed25519.PrivateKey, error) {
	st, err := s.Load()
	if err != nil {
		return nil, err
	}
	if k := st.Keys[signingKeyName]; len(k) != 0 {
		return keyOrErr(k)
	}
	var key ed25519.PrivateKey
	err = s.Update(func(st *State) error {
		if k := st.Keys[signingKeyName]; len(k) != 0 { // another process won the race
			var kerr error
			key, kerr = keyOrErr(k)
			return kerr
		}
		_, priv, gerr := ed25519.GenerateKey(rand.Reader)
		if gerr != nil {
			return fmt.Errorf("backup: generate signing key: %w", gerr)
		}
		if st.Keys == nil {
			st.Keys = make(map[string]secret)
		}
		st.Keys[signingKeyName] = secret(priv)
		key = priv
		return nil
	})
	return key, err
}

func keyOrErr(k secret) (ed25519.PrivateKey, error) {
	if len(k) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("backup: stored signing key is %d bytes, want %d", len(k), ed25519.PrivateKeySize)
	}
	return ed25519.PrivateKey(k), nil
}

// Sign signs manifest.json's exact bytes. The private key never leaves the
// store.
func (s *Store) Sign(manifest []byte) ([]byte, error) {
	k, err := s.signingKey()
	if err != nil {
		return nil, err
	}
	return ed25519.Sign(k, manifest), nil
}

// PublicKey is what box.json records and what Check verifies against.
func (s *Store) PublicKey() (ed25519.PublicKey, error) {
	k, err := s.signingKey()
	if err != nil {
		return nil, err
	}
	return k.Public().(ed25519.PublicKey), nil
}

// Check verifies manifest.json against sig and returns it parsed. The
// signature is checked before the bytes are parsed, so nothing unsigned is
// ever interpreted; path is where the manifest was found, and a genuine one
// copied into another backup's folder would otherwise pass.
func Check(pub ed25519.PublicKey, manifest, sig []byte, path string) (Manifest, error) {
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, manifest, sig) {
		return Manifest{}, ErrBadSignature
	}
	m, err := Decode(manifest)
	if err != nil {
		return Manifest{}, err
	}
	want, err := Key(m.BoxID, m.Kind, m.Subject, m.ID, "manifest.json")
	if err != nil {
		return Manifest{}, err
	}
	if path != want {
		return Manifest{}, fmt.Errorf("%w (it describes %s, not %s)", ErrBadSignature, want, path)
	}
	return m, nil
}

// Stage copies one data file into staging and checks it against the manifest
// as it goes. Hashing the stream being written, rather than reading the
// destination again afterwards, is what makes the verified bytes the ones
// used: a destination can answer a second read differently. The caller must
// discard dst's contents on error.
func Stage(open func() (io.ReadCloser, error), dst io.Writer, f File) (err error) {
	src, err := open()
	if err != nil {
		return fmt.Errorf("backup: open %s: %w", f.Name, err)
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	h := sha256.New()
	// One byte past the size, so a longer file is seen as longer rather than
	// copied to the end.
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, f.Bytes+1))
	if err != nil {
		return fmt.Errorf("backup: copy %s: %w", f.Name, err)
	}
	if n != f.Bytes || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("%w: %s doesn't match its checksum", ErrDamaged, f.Name)
	}
	return nil
}
