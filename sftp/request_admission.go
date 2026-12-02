package sftp

import sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"

// RequestAdmission runs before a request takes a result slot or the send lock.
// It may wait for capacity until closed (connection) or cancel (request) is
// signaled. After admission, sent releases the writer reservation once the
// send attempt finishes. release frees the in-flight reservation on reply,
// send failure or disconnect. Either callback may be nil.
type RequestAdmission func(closed, cancel <-chan struct{}, req sshfx.PacketMarshaller) (sent, release func(), err error)

// WithDispatchAdmission installs an optional request scheduler.
func WithDispatchAdmission(admit RequestAdmission) ClientOption {
	return func(cl *Client) error {
		cl.conn.admit = admit
		return nil
	}
}

// A registered request holds its slot until reply, write failure or disconnect.
type pendingRequest struct {
	ch      chan<- result
	release func()
}

// Once dispatch registers the pending reply, it transfers release to that
// reply. Until then, a failed send must return both reservations.
type sendReservation struct {
	sent, release func()
}

func (r *sendReservation) finish() {
	if r.release != nil {
		r.release()
	}
	if r.sent != nil {
		r.sent()
	}
}
