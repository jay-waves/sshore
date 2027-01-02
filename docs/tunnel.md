# Tunnel architecture

See also [mount ownership](mount.md#ownership). Both loops borrow the transport and
join their work before its owner closes the connection.

## Ownership

The [worker entry point](../tunnel/tunnel_main.cpp) selects capture or forward.
Both use the [same session loop](../tunnel/tunnel_loop.hpp). Direction describes
lifetime and calls, independently of which end initiated SSH.

| Owner | Owns | Borrows |
| --- | --- | --- |
| Worker or SSH launcher | I/O context and stdio or SSH transport | platform resources supplied at startup |
| Session loop | Yamux multiplexer and flow group | context, transport and service callback |
| [Multiplexer](../common/yamux_stream.hpp) | [protocol session](../common/yamux.hpp) and per-stream events | transport |
| Flow group | stop source, active count and drain notification | executor from the context |
| [Capture session](../tunnel/tunnel_client_impl.hpp) | listener, capture backend and UDP associations | context and mux during service |
| [Forward task](../tunnel/forward_main.cpp) | moved stream handle and destination socket lifetime | mux and context |
| [Relay tasks](../tunnel/tunnel_relay.hpp) | directional buffers in coroutine frames | socket and stream until both directions join |
| UDP association | pending datagrams and idle state | session lifetime while its flow is running |

Core calls follow one direction. Capture and forward services use stream handles.
Handles borrow the mux. The mux calls the transport. Protocol state never owns a
worker, a flow task or the context. A stream destructor releases its ID in the mux.
A completion handler borrows the flow group to retire one active task.

The [address pool](../tunnel/tunnel_pool.hpp) owns address, TCP and UDP leases through
platform handles. Its registry stores lookup hints. Neither the mux nor relay buffers
hold a lease. The pool allocates no packet memory.

## Shutdown and buffers

1. The session races mux I/O against the service. The first exit cancels the other
   branch. Admission stops before the group is joined.
2. Shut down the mux to wake blocked stream operations. Request cancellation and
   wait for the last flow completion to retire. UDP cleanup erases its table entry.
3. Destroy the flow group and mux. The outer owner may now release the transport,
   capture resources and context.

Each TCP direction reuses its own 64 KiB buffer through the awaited write. UDP
moves a queued packet into the sending coroutine so its bytes survive suspension.
A buffer never needs shared ownership of the context. Capy supplies the flow frame
allocator. A session-wide arena would retain short-lived packets until disconnect.
