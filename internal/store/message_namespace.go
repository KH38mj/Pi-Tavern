package store

import (
	"crypto/sha256"
	"os"
	"sync"
)

// SQLite serializes durable receipts. All handles to the same database in the
// host must also agree on operations already consumed in RAM. Retain only an
// opaque operation fingerprint and candidate ID until the last handle closes;
// neither ephemeral payloads nor their receipts may enter the database.
type messageNamespace struct {
	mu      sync.Mutex
	ram     map[[32]byte]string
	file    os.FileInfo
	handles int
}

var messageFiles = struct {
	sync.Mutex
	open map[*messageNamespace]bool
}{open: make(map[*messageNamespace]bool)}

func acquireMessageNamespace(path string) (*messageNamespace, error) {
	ns := &messageNamespace{handles: 1, ram: make(map[[32]byte]string)}
	if path == ":memory:" {
		return ns, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	messageFiles.Lock()
	defer messageFiles.Unlock()
	for other := range messageFiles.open {
		if os.SameFile(other.file, info) {
			other.handles++
			return other, nil
		}
	}
	ns.file = info
	messageFiles.open[ns] = true
	return ns, nil
}

func (n *messageNamespace) release() {
	if n == nil || n.file == nil {
		return
	}
	messageFiles.Lock()
	defer messageFiles.Unlock()
	n.handles--
	if n.handles == 0 {
		delete(messageFiles.open, n)
	}
}

func operationKey(m MessageWrite) [32]byte { return sha256.Sum256([]byte(m.OperationID)) }
