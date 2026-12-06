// Package artifactstorage provides the Agent host's private saved-artifact
// content storage. It is not a static file server or a path-based model tool.
package artifactstorage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/artifact"
)

type Files struct{ root *os.Root }

func NewFiles(directory string) (*Files, error) {
	if directory == "" {
		return nil, fmt.Errorf("artifact storage directory is required")
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create private artifact storage directory: %w", err)
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("artifact storage must be a private directory")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, fmt.Errorf("open private artifact storage directory: %w", err)
	}
	return &Files{root: root}, nil
}

func (f *Files) Close() error { return f.root.Close() }

func storageError(class agentsdk.ErrorClass, code string) error {
	return &agentsdk.Error{Class: class, Code: "agent.conversation." + code}
}

func ownerKey(authority agentsdk.ConversationAuthority) (string, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.TenantID == "" || authority.UserID == "" {
		return "", storageError("forbidden", "artifact_storage_denied")
	}
	raw, err := json.Marshal([]string{authority.RuntimeID, authority.TenantID, authority.UserID})
	if err != nil {
		return "", fmt.Errorf("encode artifact storage owner identity: %w", err)
	}
	return artifact.Hash(raw), nil
}

func (f *Files) owner(authority agentsdk.ConversationAuthority, create bool) (*os.Root, error) {
	key, err := ownerKey(authority)
	if err != nil {
		return nil, err
	}
	if create {
		if err = f.root.Mkdir(key, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, storageError("unavailable", "artifact_storage_unavailable")
		}
	}
	info, err := f.root.Lstat(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil, storageError("not_found", "artifact_content_not_found")
	}
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, storageError("unavailable", "artifact_storage_unavailable")
	}
	root, err := f.root.OpenRoot(key)
	if err != nil {
		return nil, storageError("unavailable", "artifact_storage_unavailable")
	}
	return root, nil
}

func referenceHash(reference string) (string, error) {
	if !strings.HasPrefix(reference, "content_") {
		return "", storageError("bad_request", "artifact_storage_reference_invalid")
	}
	hash := strings.TrimPrefix(reference, "content_")
	raw, err := hex.DecodeString(hash)
	if err != nil || len(raw) != 32 || strings.ToLower(hash) != hash {
		return "", storageError("bad_request", "artifact_storage_reference_invalid")
	}
	return hash, nil
}

func read(root *os.Root, hash string) (_ []byte, returnErr error) {
	file, err := root.Open(hash + ".json")
	if errors.Is(err, os.ErrNotExist) {
		return nil, storageError("not_found", "artifact_content_not_found")
	}
	if err != nil {
		return nil, errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("open artifact content: %w", err))
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close artifact content file: %w", closeErr))
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("stat artifact content: %w", err))
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, storageError("unavailable", "artifact_storage_unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(file, artifact.MaxBytes+1))
	if err != nil {
		return nil, errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("read artifact content: %w", err))
	}
	if len(raw) > artifact.MaxBytes || artifact.Hash(raw) != hash {
		return nil, storageError("unavailable", "artifact_content_mismatch")
	}
	return raw, nil
}

func (f *Files) ReadArtifactContent(ctx context.Context, reference string, authority agentsdk.ConversationAuthority) (_ []byte, returnErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hash, err := referenceHash(reference)
	if err != nil {
		return nil, err
	}
	root, err := f.owner(authority, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close artifact owner directory: %w", closeErr))
		}
	}()
	raw, err := read(root, hash)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return raw, nil
}

// ReadArtifactContents is the collection boundary used by receipt validation.
// It resolves the owner directory once and reads immutable objects directly;
// it does not loop over ReadArtifactContent and therefore avoids repeated
// owner resolution/open/close work while preserving per-reference failures.
func (f *Files) ReadArtifactContents(ctx context.Context, references []string, authority agentsdk.ConversationAuthority) (_ [][]byte, _ []error, returnErr error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	values := make([][]byte, len(references))
	itemErrors := make([]error, len(references))
	if len(references) == 0 {
		return values, itemErrors, nil
	}
	root, err := f.owner(authority, false)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close artifact owner directory after batch read: %w", closeErr))
		}
	}()
	for index, reference := range references {
		if err = ctx.Err(); err != nil {
			return nil, nil, err
		}
		hash, referenceErr := referenceHash(reference)
		if referenceErr != nil {
			itemErrors[index] = referenceErr
			continue
		}
		values[index], itemErrors[index] = read(root, hash)
	}
	return values, itemErrors, nil
}

func (f *Files) PutArtifactContent(ctx context.Context, hash string, raw []byte, authority agentsdk.ConversationAuthority) (_ string, returnErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	reference := "content_" + hash
	if _, err := referenceHash(reference); err != nil {
		return "", err
	}
	if len(raw) == 0 || len(raw) > artifact.MaxBytes || artifact.Hash(raw) != hash {
		return "", storageError("bad_request", "artifact_content_mismatch")
	}
	root, err := f.owner(authority, true)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close artifact owner directory: %w", closeErr))
		}
	}()
	if _, err = read(root, hash); err == nil {
		return reference, nil
	}
	var coded *agentsdk.Error
	if !errors.As(err, &coded) || coded.Class != "not_found" {
		return "", err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return "", err
	}
	name := ".pending_" + hex.EncodeToString(nonce[:])
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("create pending artifact content: %w", err))
	}
	fileClosed := false
	defer func() {
		if !fileClosed {
			if closeErr := file.Close(); closeErr != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close pending artifact content: %w", closeErr))
			}
		}
		if removeErr := root.Remove(name); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove pending artifact content: %w", removeErr))
		}
	}()
	if n, writeErr := file.Write(raw); writeErr != nil {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("write pending artifact content: %w", writeErr))
	} else if n != len(raw) {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"), io.ErrShortWrite)
	}
	if err = file.Sync(); err != nil {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("sync pending artifact content: %w", err))
	}
	if err = file.Close(); err != nil {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("close pending artifact content: %w", err))
	}
	fileClosed = true
	if err = ctx.Err(); err != nil {
		return "", err
	}
	if err = root.Rename(name, hash+".json"); err != nil {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("commit artifact content: %w", err))
	}
	directory, err := root.Open(".")
	if err != nil {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"), fmt.Errorf("open artifact directory for sync: %w", err))
	}
	syncErr := directory.Sync()
	closeErr := directory.Close()
	if syncErr != nil || closeErr != nil {
		return "", errors.Join(storageError("unavailable", "artifact_storage_unavailable"),
			wrapStorageError("sync artifact directory", syncErr),
			wrapStorageError("close artifact directory", closeErr),
		)
	}
	return reference, nil
}

func wrapStorageError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

var _ agentsdk.ConversationArtifactStorage = (*Files)(nil)
