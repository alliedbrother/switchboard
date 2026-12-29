import Foundation
import Security

/// Stores the hub address and device token as one Keychain item, so the token
/// can never be paired with an address it was not issued for, and a failed
/// write leaves the previous pairing in place.
public final class KeychainStore: CredentialStore, @unchecked Sendable {
    private let service: String
    private let delete: @Sendable (CFDictionary) -> OSStatus

    /// `delete` is replaced in tests, which never reach the real Keychain.
    public init(service: String = "app.switchboard.device", delete: @escaping @Sendable (CFDictionary) -> OSStatus = { SecItemDelete($0) }) {
        self.service = service
        self.delete = delete
    }

    private var key: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service, kSecAttrAccount as String: "hub-pairing"]
    }

    private struct Item: Codable { let hub: URL; let token: String }

    public func load() -> (hub: URL, token: String)? {
        var q = key
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        var out: AnyObject?
        guard SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess, let data = out as? Data,
              let item = try? JSONDecoder().decode(Item.self, from: data), TransportPolicy.allows(item.hub)
        else { return nil }
        return (item.hub, item.token)
    }

    public func save(hub: URL, token: String) throws {
        let data = try JSONEncoder().encode(Item(hub: hub, token: token))
        var status = SecItemUpdate(key as CFDictionary, [kSecValueData as String: data] as CFDictionary)
        if status == errSecItemNotFound {
            var add = key
            add[kSecValueData as String] = data
            add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            status = SecItemAdd(add as CFDictionary, nil)
        }
        guard status == errSecSuccess else { throw HubError.badRequest("The Keychain refused the pairing (\(status)).") }
    }

    public func clear() throws {
        let status = delete(key as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else {
            throw HubError.badRequest("The Keychain would not remove the pairing (\(status)).")
        }
    }
}
