package backend

// MaxDistKeyBytes is the longest key, in bytes, the distributed backend
// accepts.
//
// Nodes send each other the key of a read or a delete in the request
// line, which has room for a few kilobytes, and a byte of a key can take
// three there once it is escaped. A longer key could be written — a
// write carries its key in the request body — and then neither be read
// through another node nor deleted on its replicas. The limit is what
// fits in the worst case with room to spare; Set refuses a key over it
// with sentinel.ErrKeyTooLong.
const MaxDistKeyBytes = 1024
