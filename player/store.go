package player

// Store persists per-bridge data between runs. It is the subset of the
// woodhouse client store this package needs, declared here rather than
// imported so the package can be tested without one - the same reasoning as
// woodhouse-bravia's tv.Store.
type Store interface {
	Set(key string, value []byte) error
	Has(key string) bool
	Get(key string) ([]byte, error)
	Del(key string) error
}
