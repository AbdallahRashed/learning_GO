package kvstore

import (
	"bytes"
	"errors"
	"testing"
)

// Native fuzzing (Go 1.18). `go test` runs only the seed corpus below and
// the saved failures in testdata/fuzz/; `go test -fuzz=FuzzReadRecord`
// generates new inputs, guided by code coverage, until stopped.
//
// Property: decoding arbitrary bytes never panics, never over-allocates,
// and anything it accepts re-encodes to exactly the bytes it read.
func FuzzReadRecord(f *testing.F) {
	f.Add(encode(record{key: []byte("k"), value: []byte("v")}))
	f.Add(encode(record{key: []byte("gone"), tombstone: true}))
	f.Add([]byte{})
	f.Add(make([]byte, headerLen))
	f.Fuzz(func(t *testing.T, data []byte) {
		rec, n, err := readRecord(bytes.NewReader(data))
		if err != nil {
			return
		}
		if again := appendRecord(nil, rec); !bytes.Equal(again, data[:n]) {
			t.Fatalf("accepted %x but re-encodes to %x", data[:n], again)
		}
	})
}

// A model-based fuzz test: the fuzzer's bytes are a program of store
// operations, run against the Store and against a plain map. Like the
// proptest test in learning_rust's kvs, but coverage-guided and built in.
//
// Each 3 bytes are one op: [kind, key, value length].
func FuzzStoreModel(f *testing.F) {
	f.Add([]byte{0, 1, 3, 0, 2, 0, 3, 1, 0})          // set, set, remove
	f.Add([]byte{0, 5, 9, 2, 0, 0, 0, 5, 1, 2, 0, 0}) // set, reopen, overwrite, reopen
	f.Fuzz(func(t *testing.T, program []byte) {
		dir := t.TempDir()
		s, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { s.Close() }()
		model := map[string]string{}
		for i := 0; i+2 < len(program) && i < 300; i += 3 {
			key := string([]byte{'k', program[i+1] % 8}) // few keys: lots of overwrites
			switch program[i] % 3 {
			case 0:
				v := bytes.Repeat([]byte{program[i+1]}, int(program[i+2]%32))
				if err := s.Set([]byte(key), v); err != nil {
					t.Fatal(err)
				}
				model[key] = string(v)
			case 1:
				err := s.Remove([]byte(key))
				if _, ok := model[key]; ok != (err == nil) || (err != nil && !errors.Is(err, ErrNotFound)) {
					t.Fatalf("remove %q: %v (in model: %v)", key, err, ok)
				}
				delete(model, key)
			case 2:
				s.Close()
				if s, err = Open(dir, Options{}); err != nil {
					t.Fatal(err)
				}
			}
			for k, want := range model {
				if got, err := s.Get([]byte(k)); err != nil || string(got) != want {
					t.Fatalf("op %d: Get(%q) = %q, %v; want %q", i/3, k, got, err, want)
				}
			}
			if s.Stats().Keys != len(model) {
				t.Fatalf("op %d: %d keys, model has %d", i/3, s.Stats().Keys, len(model))
			}
		}
	})
}
