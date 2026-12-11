package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/heyblueteam/cobalt/internal/routerproto"
)

const maxStateBytes = 64 << 10

type stateStore interface {
	Load() (routerproto.CachedStateV1, error)
	Save(routerproto.CachedStateV1) error
	Remove() error
}

type StateStore struct {
	Path string
}

func (s StateStore) Load() (routerproto.CachedStateV1, error) {
	file, err := os.Open(s.Path)
	if err != nil {
		return routerproto.CachedStateV1{}, err
	}
	defer file.Close()

	var state routerproto.CachedStateV1
	if err := decodeBoundedJSON(file, maxStateBytes, &state); err != nil {
		return routerproto.CachedStateV1{}, fmt.Errorf("decode router state: %w", err)
	}
	if err := routerproto.ValidateCachedState(state); err != nil {
		return routerproto.CachedStateV1{}, fmt.Errorf("validate router state: %w", err)
	}
	return state, nil
}

// Save durably replaces the state file. The file is synced before rename and
// the containing directory is synced after rename, so a successful return is
// the router's crash-safe point before its in-memory pointer changes.
func (s StateStore) Save(state routerproto.CachedStateV1) error {
	if err := routerproto.ValidateCachedState(state); err != nil {
		return fmt.Errorf("validate router state: %w", err)
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create router state directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".router-state-*")
	if err != nil {
		return fmt.Errorf("create temporary router state: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temporary router state: %w", err)
	}
	encoder := json.NewEncoder(tmp)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(state); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("encode router state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary router state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary router state: %w", err)
	}
	if err := os.Rename(tmpName, s.Path); err != nil {
		return fmt.Errorf("replace router state: %w", err)
	}

	directory, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open router state directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync router state directory: %w", err)
	}
	return nil
}

// Remove durably clears the cached active state. Syncing the directory makes
// the unlink crash-safe before callers consider project deletion complete.
func (s StateStore) Remove() error {
	dir := filepath.Dir(s.Path)
	removeErr := os.Remove(s.Path)
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("remove router state: %w", removeErr)
	}

	directory, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) && errors.Is(removeErr, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open router state directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync router state directory: %w", err)
	}
	return nil
}

func ensureJSONEnd(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("JSON document contains multiple values")
	}
	return fmt.Errorf("decode JSON document trailer: %w", err)
}

func decodeBoundedJSON(reader io.Reader, limit int64, value any) error {
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return fmt.Errorf("JSON body exceeds %d bytes", limit)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	return ensureJSONEnd(decoder)
}
