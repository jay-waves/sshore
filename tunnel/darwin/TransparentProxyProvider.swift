import Foundation
import NetworkExtension

// macOS demo only. Route one documentation address to a TCP echo handler.
// The production adapter would hand accepted flows to the C++ tunnel core.
final class TransparentProxyProvider: NETransparentProxyProvider {
    override func startProxy(options: [String: Any]? = nil,
                             completionHandler: @escaping (Error?) -> Void) {
        let settings = NETransparentProxyNetworkSettings(tunnelRemoteAddress: "127.0.0.1")
        let destination = NWHostEndpoint(hostname: "192.0.2.1", port: "8080")
        settings.includedNetworkRules = [
            NENetworkRule(destinationNetwork: destination, prefix: 32, protocol: .TCP)
        ]
        setTunnelNetworkSettings(settings, completionHandler: completionHandler)
    }

    override func handleNewFlow(_ flow: NEAppProxyFlow) -> Bool {
        guard let tcp = flow as? NEAppProxyTCPFlow else { return false }
        tcp.open(withLocalEndpoint: nil) { error in
            if let error {
                Self.close(tcp, error)
            } else {
                Self.echo(tcp)
            }
        }
        return true
    }

    private static func echo(_ flow: NEAppProxyTCPFlow) {
        flow.readData { data, error in
            guard error == nil, let data, !data.isEmpty else {
                close(flow, error)
                return
            }
            flow.write(data) { error in
                if let error {
                    close(flow, error)
                } else {
                    echo(flow)
                }
            }
        }
    }

    private static func close(_ flow: NEAppProxyTCPFlow, _ error: Error?) {
        flow.closeReadWithError(error)
        flow.closeWriteWithError(error)
    }
}
