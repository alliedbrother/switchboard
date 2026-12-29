import Foundation

// The wire types live in Generated/Contract.swift, generated from api/openapi.yaml.

extension Conversation: Identifiable {}
extension Message: Identifiable {}
extension Account: Identifiable {}
extension Device: Identifiable {}

extension SearchResult: Identifiable {
    public var id: String { conversation.id }
}

public enum HubError: Error, Equatable, LocalizedError {
    case unauthorized
    case pairingRejected
    case badRequest(String)
    case accountRejected(String)
    case server(Int, String)
    case unreachable(String)
    case insecureTransport(String)
    case redirected

    public var errorDescription: String? {
        switch self {
        case .unauthorized: "This device is no longer paired with the hub."
        case .pairingRejected: "The pairing code is wrong, used or expired."
        case .badRequest(let m): m
        case .accountRejected(let m): m
        case .server(let c, let m): "The hub answered \(c): \(m)"
        case .unreachable(let m): "The hub cannot be reached: \(m)"
        case .insecureTransport(let h): "\(h) is not a private address, so the hub must use https."
        case .redirected: "The hub address redirected somewhere else, so Switchboard did not send your credentials."
        }
    }
}

/// Plain http is accepted only for addresses that never leave a private network;
/// anything else must use https, because every request carries the device token.
public enum TransportPolicy {
    public static func allows(_ url: URL) -> Bool {
        guard let scheme = url.scheme?.lowercased(), let host = url.host?.lowercased(), !host.isEmpty else { return false }
        if scheme == "https" { return true }
        guard scheme == "http" else { return false }
        return isPrivate(host)
    }

    static func isPrivate(_ host: String) -> Bool {
        if host == "localhost" || host.hasSuffix(".local") || host.hasSuffix(".ts.net") || host == "::1" { return true }
        if host.hasPrefix("fd") && host.contains(":") { return true } // unique local IPv6
        let p = host.split(separator: ".").compactMap { Int($0) }
        guard p.count == 4, p.allSatisfy({ (0...255).contains($0) }) else { return false }
        switch (p[0], p[1]) {
        case (127, _), (10, _), (192, 168), (169, 254): return true
        case (172, 16...31): return true
        case (100, 64...127): return true // Tailscale's address range
        default: return false
        }
    }
}
