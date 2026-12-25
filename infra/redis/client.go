package redis

import (
	"errors"
	"net/url"
	"strings"

	"github.com/redis/go-redis/v9"
)

// Config defines the configuration parameters for establishing a Redis connection.
type Config struct {
	// URL is parsed by go-redis ParseURL, for example
	// "redis://user:password@localhost:6379/0" or "rediss://..." for TLS. The
	// path selects the database number.
	URL string `json:"url" yaml:"url"`
}

// NewClient creates and returns a new Redis client instance based on the provided configuration.
// It parses the Redis URL and builds the client; go-redis connects lazily on first use, so
// connectivity errors surface when the client is actually used rather than at construction time.
// go-redis may resolve the host name here, which takes up to two seconds with a slow resolver.
// Returns an error if the URL is invalid; it does not quote a URL that has credentials.
func NewClient(conf Config) (*redis.Client, error) {
	options, err := redis.ParseURL(conf.URL)
	if err != nil {
		// A *url.Error embeds the raw URL. go-redis's own errors quote the port,
		// path or query, which hold part of the password when it contains an
		// unescaped "/", "?" or "#". An "@" is what a URL with credentials has.
		if _, ok := errors.AsType[*url.Error](err); ok || strings.Contains(conf.URL, "@") {
			return nil, errors.New("redis: invalid url (details withheld, they can contain the password); percent-encode reserved characters in the password")
		}
		return nil, err
	}
	return redis.NewClient(options), nil
}
