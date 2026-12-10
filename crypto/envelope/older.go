package envelope

import (
	"context"
	"errors"
)

// WithOlder is a KEK that wraps with current and unwraps with current or,
// where current does not open a wrap, with the first of older that does.
// It moves values from one kind of KEK to another, such as from a
// symmetric key to an asymmetric one (crypto/envelope/kekhpke): a process
// reads what an older KEK sealed while [RewrapColumn] moves it under
// current. Each KEK must authenticate its own wraps (the KEK contract,
// crypto/envelope/kektest), so trying the next one opens nothing the first
// refused for tampering; every older KEK sees each wrap current refused.
// Name current's keys apart from the older KEKs' keys: RewrapColumn takes
// a value whose key ID is current's as moved already.
//
// It panics if current or an older KEK is nil.
func WithOlder(current KEK, older ...KEK) KEK {
	if current == nil {
		panic("envelope: WithOlder needs a current KEK")
	}
	for _, k := range older {
		if k == nil {
			panic("envelope: WithOlder got a nil older KEK")
		}
	}
	return withOlder{current: current, older: older}
}

type withOlder struct {
	current KEK
	older   []KEK
}

func (k withOlder) KeyID() string { return k.current.KeyID() }

func (k withOlder) Wrap(ctx context.Context, dek []byte) (string, []byte, error) {
	return k.current.Wrap(ctx, dek)
}

func (k withOlder) Unwrap(ctx context.Context, keyID string, wrapped []byte) ([]byte, error) {
	dek, err := k.current.Unwrap(ctx, keyID, wrapped)
	if err == nil {
		return dek, nil
	}
	errs := []error{err}
	for _, o := range k.older {
		dek, err := o.Unwrap(ctx, keyID, wrapped)
		if err == nil {
			return dek, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}
