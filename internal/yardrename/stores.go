package yardrename

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/resourceendpoint"
)

// YardRef names a yard by its current name and its stable ID. ID is empty
// while the yard has no identity record yet.
type YardRef struct{ Name, ID string }

// StoreReadiness is what a rename must do with one store before its commit
// point.
type StoreReadiness struct {
	// Keyed reports that the store still names the yard by name; the rename
	// keys it by the yard's stable ID.
	Keyed bool
	// Consequence describes that keying for the confirmation plan.
	Consequence string
	// Refusals are the independent reasons the store cannot be keyed.
	Refusals []error
}

// IDKeyedStore is a store that names yards. A rename keys it by the yard's
// stable ID before its commit point; a store keyed by ID stays the yard's
// across the commit and stays valid for the old name after a rollback.
// KeyByID is idempotent, so recovery and a repeated rename can run it again.
type IDKeyedStore struct {
	Name      string
	Readiness func(ctx context.Context, yard YardRef) (StoreReadiness, error)
	KeyByID   func(ctx context.Context, yard YardRef) error
}

// KeyedStore is a store the plan keys by ID before its commit point.
type KeyedStore struct {
	Store       string `json:"store"`
	Consequence string `json:"consequence"`
}

// ObserveStores asks every store whether it still names yard, in order, and
// collects every independent refusal; a failed read is its own refusal.
func ObserveStores(ctx context.Context, stores []IDKeyedStore, yard YardRef) ([]KeyedStore, []error) {
	var keyed []KeyedStore
	var refusals []error
	for _, store := range stores {
		readiness, err := store.Readiness(ctx, yard)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("read the %s of yard %s: %w", store.Name, yard.Name, err))
			continue
		}
		refusals = append(refusals, readiness.Refusals...)
		if readiness.Keyed {
			keyed = append(keyed, KeyedStore{Store: store.Name, Consequence: readiness.Consequence})
		}
	}
	return keyed, refusals
}

// EndpointStore is the saved resource endpoints under dataHome.
func EndpointStore(dataHome string) IDKeyedStore {
	directory := filepath.Join(dataHome, "resource-endpoints")
	return IDKeyedStore{
		Name: "resource endpoints",
		Readiness: func(_ context.Context, yard YardRef) (StoreReadiness, error) {
			resources, err := resourceendpoint.YardAllocations(directory, yard.Name)
			if err != nil || len(resources) == 0 {
				return StoreReadiness{}, err
			}
			return StoreReadiness{Keyed: true, Consequence: fmt.Sprintf("key the saved resource endpoints %s of %s by its stable ID",
				strings.Join(resources, ", "), yard.Name)}, nil
		},
		KeyByID: func(ctx context.Context, yard YardRef) error {
			_, err := resourceendpoint.KeyYardByID(ctx, directory, yard.Name, yard.ID)
			return err
		},
	}
}

func (engine Engine) store(name string) (IDKeyedStore, bool) {
	for _, store := range engine.Stores {
		if store.Name == name {
			return store, store.KeyByID != nil
		}
	}
	return IDKeyedStore{}, false
}

func validKeyed(keyed []KeyedStore) error {
	seen := map[string]bool{}
	for _, store := range keyed {
		if store.Store == "" || seen[store.Store] {
			return errors.New("invalid yard rename store")
		}
		seen[store.Store] = true
	}
	return nil
}

// keyStores keys every store the plan names by the yard's stable ID.
func (engine Engine) keyStores(ctx context.Context, plan Plan) error {
	yard := YardRef{Name: plan.Old, ID: plan.ID}
	for _, keyed := range plan.Keyed {
		if err := engine.hit(keyed.Store); err != nil {
			return err
		}
		store, _ := engine.store(keyed.Store)
		if err := store.KeyByID(ctx, yard); err != nil {
			return fmt.Errorf("key the %s of yard %s by its stable ID: %w", keyed.Store, plan.Old, err)
		}
	}
	return nil
}
