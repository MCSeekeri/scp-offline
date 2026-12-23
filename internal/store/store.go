package store

import (
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/MCSeekeri/scp-offline/internal/model"
)

var bucketURLs = []byte("urls")

// Store is a small persistent URL-state store backed by bbolt.
type Store struct {
	db *bolt.DB
}

func Open(path string) (*Store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open state db: %w", err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(bucketURLs)
		return err
	}); err != nil {
		db.Close()
		return nil, fmt.Errorf("init state db: %w", err)
	}
	return &Store{db: db}, nil
}

func OpenReadOnly(path string) (*Store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("open state db read-only: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Get(rawURL string) (model.Item, bool, error) {
	var it model.Item
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketURLs)
		if b == nil {
			return nil
		}
		v := b.Get([]byte(rawURL))
		if v == nil {
			return nil
		}
		found = true
		return json.Unmarshal(v, &it)
	})
	return it, found, err
}

func (s *Store) Put(it model.Item) error {
	return s.PutMany([]model.Item{it})
}

// PutMany stores a batch of items in a single transaction.
func (s *Store) PutMany(items []model.Item) error {
	if len(items) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketURLs)
		if b == nil {
			return fmt.Errorf("state db missing urls bucket")
		}
		for _, it := range items {
			data, err := json.Marshal(it)
			if err != nil {
				return err
			}
			if err := b.Put([]byte(it.URL), data); err != nil {
				return err
			}
		}
		return nil
	})
}

// ForEach invokes fn for every item. Returning a non-nil error stops iteration.
func (s *Store) ForEach(fn func(model.Item) error) error {
	return s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketURLs)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var it model.Item
			if err := json.Unmarshal(v, &it); err != nil {
				return err
			}
			return fn(it)
		})
	})
}
