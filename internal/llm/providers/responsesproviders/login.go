package responsesproviders

import "errors"

// ErrSignInRequired reports a missing or rejected login when NoLogin is set.
var ErrSignInRequired = errors.New("sign in required")

func login[C any](noLogin bool, prompt func() (*C, error)) (*C, error) {
	if noLogin {
		return nil, ErrSignInRequired
	}
	return prompt()
}
