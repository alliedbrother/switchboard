import Foundation
import Testing
@testable import SwitchboardKit
@testable import SwitchboardUI

// Intents: a Mac pairs only over https or a private address; "Forget" and "Revoke" differ;
// a revoke that fails leaves the pairing in place so the device can try again.

extension StubbedNetwork {
@MainActor @Suite struct SessionTests {
    func session(_ store: CredentialStore = MemoryCredentialStore()) -> Session {
        Session(store: store, deviceName: "Test Mac", makeClient: { client(token: $1, url: $0.absoluteString) })
    }

    @Test func pairingStoresTheHubAndTokenTogether() async throws {
        Stub.seen = []
        Stub.handler = { _ in reply(200, Data(#"{"token":"tok-1"}"#.utf8)) }
        let store = MemoryCredentialStore()
        let s = session(store)
        await s.pair(hub: "https://hub.example.net", code: "AAAAA-BBBBB-CCCCC")
        #expect(s.inbox != nil)
        #expect(store.load()?.token == "tok-1")
        #expect(store.load()?.hub.absoluteString == "https://hub.example.net")
    }

    @Test func aPublicCleartextAddressIsRefusedBeforeAnyRequest() async {
        Stub.seen = []
        let s = session()
        await s.pair(hub: "http://hub.example.net", code: "AAAAA-BBBBB-CCCCC")
        #expect(s.inbox == nil)
        #expect(s.pairingError == HubError.insecureTransport("hub.example.net").errorDescription)
        #expect(Stub.seen.isEmpty)
    }

    @Test func aPairingLinkToAPublicCleartextHubIsRefused() async {
        Stub.seen = []
        let s = session()
        await s.pair(hub: "switchboard://pair?hub=http%3A%2F%2Fhub.example.net&code=X", code: "")
        #expect(s.inbox == nil)
        #expect(Stub.seen.isEmpty)
    }

    @Test func aWrongCodeShowsTheRejection() async {
        Stub.handler = { _ in reply(403, Data(#"{"error":"bad code"}"#.utf8)) }
        let s = session()
        await s.pair(hub: "https://hub.example.net", code: "WRONG")
        #expect(s.inbox == nil)
        #expect(s.pairingError == HubError.pairingRejected.errorDescription)
    }

    @Test func forgettingKeepsTheDeviceAtTheHub() async throws {
        Stub.seen = []
        let store = MemoryCredentialStore()
        try store.save(hub: URL(string: "https://hub.example.net")!, token: "t")
        let s = session(store)
        s.forget()
        #expect(s.inbox == nil)
        #expect(store.load() == nil)
        #expect(Stub.seen.isEmpty)
    }

    @Test func revokingAsksTheHubThenForgets() async throws {
        Stub.seen = []
        Stub.handler = { _ in reply(200, Data(#"{"status":"revoked"}"#.utf8)) }
        let store = MemoryCredentialStore()
        try store.save(hub: URL(string: "https://hub.example.net")!, token: "t")
        let s = session(store)
        await s.revokeAndForget()
        #expect(Stub.seen.last?.httpMethod == "DELETE")
        #expect(Stub.seen.last?.url?.path == "/v1/devices/current")
        #expect(store.load() == nil)
        #expect(s.inbox == nil)
    }

    @Test func aFailedRevokeKeepsThePairing() async throws {
        Stub.handler = { _ in reply(500, Data(#"{"error":"down"}"#.utf8)) }
        let store = MemoryCredentialStore()
        try store.save(hub: URL(string: "https://hub.example.net")!, token: "t")
        let s = session(store)
        await s.revokeAndForget()
        #expect(store.load()?.token == "t")
        #expect(s.inbox != nil)
        #expect(s.notice?.contains("still paired") == true)
    }

    // Intent (finding "mac-forget-failure"): Forget never claims success when the saved pairing could not be
    // deleted; the Mac stays paired and says why.
    @Test func forgetFailureKeepsThePairingAndIsShown() async throws {
        let store = FailingClearStore()
        try store.save(hub: URL(string: "https://hub.example.net")!, token: "t")
        let s = session(store)
        s.forget()
        #expect(s.inbox != nil)
        #expect(s.notice?.contains("Could not forget this Mac") == true)
        #expect(s.notice?.contains("still paired") == true)
    }

    @Test func aHubRefusalDetachesEvenWhenTheSavedPairingCannotBeDeleted() async throws {
        let store = FailingClearStore()
        try store.save(hub: URL(string: "https://hub.example.net")!, token: "t")
        let s = session(store)
        s.forget(notice: "The hub no longer accepts this Mac.", hubRefused: true)
        #expect(s.inbox == nil)
        #expect(s.notice?.contains("could not be deleted") == true)
    }
}
}

struct FailingClearStore: CredentialStore {
    private let inner = MemoryCredentialStore()
    func load() -> (hub: URL, token: String)? { inner.load() }
    func save(hub: URL, token: String) throws { try inner.save(hub: hub, token: token) }
    func clear() throws { throw HubError.badRequest("The Keychain would not remove the pairing (-25293).") }
}

