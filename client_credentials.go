package courier

import "context"

// Credential is a <username,password> pair.
type Credential struct {
	Username string
	Password string
}

// CredentialFetcher is an interface that allows to fetch credentials for a client.
type CredentialFetcher interface {
	Credentials(context.Context) (*Credential, error)
}

// WithCredentialFetcher sets the specified CredentialFetcher.
func WithCredentialFetcher(fetcher CredentialFetcher) ClientOption {
	return optionFunc(func(o *clientOptions) {
		o.credentialFetcher = fetcher
	})
}

func credentialsRefresher(o *clientOptions) func() (string, string) {
	return func() (string, string) {
		ctx, cancel := context.WithTimeout(context.Background(), o.credentialFetchTimeout)
		defer cancel()

		c, err := o.credentialFetcher.Credentials(ctx)
		if err != nil {
			o.logger.Error(ctx, err, map[string]any{"message": "failed to fetch credentials"})

			return "<unknown>", ""
		}

		return c.Username, c.Password
	}
}

func initialCredentials(o *clientOptions) (string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), o.credentialFetchTimeout)
	defer cancel()

	c, err := o.credentialFetcher.Credentials(ctx)
	if err != nil {
		o.logger.Error(ctx, err, map[string]any{"message": "failed to fetch credentials"})

		return "", ""
	}

	return c.Username, c.Password
}
