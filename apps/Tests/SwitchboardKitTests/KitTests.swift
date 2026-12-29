import CoreImage
import Foundation
import Security
import Testing
@testable import SwitchboardKit

// Intents: the Mac inbox lists conversations and shows search results from the hub (SCR-34 piece 1);
// pairing and every request stay on a private or https transport; a stale reply never reaches the screen.
// Fixtures in Fixtures/ are responses captured from the real hub (cmd/testhub) reading the fixture mailbox.

func fixture(_ name: String) throws -> Data {
    try Data(contentsOf: Bundle.module.url(forResource: name, withExtension: "json", subdirectory: "Fixtures")!)
}

/// Serves canned responses so HubClient is exercised over a real URLSession without a network.
final class Stub: URLProtocol, @unchecked Sendable {
    nonisolated(unsafe) static var handler: ((URLRequest) -> (Int, Data, [String: String]))?
    nonisolated(unsafe) static var seen: [URLRequest] = []
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for r: URLRequest) -> URLRequest { r }
    override func startLoading() {
        Stub.seen.append(request)
        let (code, data, headers) = Stub.handler!(request)
        let resp = HTTPURLResponse(url: request.url!, statusCode: code, httpVersion: nil, headerFields: headers)!
        if (300..<400).contains(code), let loc = headers["Location"] {
            client?.urlProtocol(self, wasRedirectedTo: URLRequest(url: URL(string: loc)!), redirectResponse: resp)
        }
        client?.urlProtocol(self, didReceive: resp, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: data)
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

func reply(_ code: Int, _ data: Data) -> (Int, Data, [String: String]) { (code, data, [:]) }

func client(token: String? = "tok", url: String = "https://hub.example.net") -> HubClient {
    HubClient(baseURL: URL(string: url)!, token: token, session: HubClient.makeSession(protocols: [Stub.self]))
}

extension Data {
    init(reading s: InputStream) {
        self.init()
        s.open(); defer { s.close() }
        var buf = [UInt8](repeating: 0, count: 1024)
        while s.hasBytesAvailable { let n = s.read(&buf, maxLength: buf.count); if n <= 0 { break }; append(buf, count: n) }
    }
}

func sentBody() throws -> [String: Any] {
    let r = Stub.seen.last!
    return try JSONSerialization.jsonObject(with: r.httpBodyStream.map { Data(reading: $0) } ?? r.httpBody!) as! [String: Any]
}

/// Every test that sets Stub.handler runs inside this one serialized suite, because the stub is shared.
@Suite(.serialized) enum StubbedNetwork {}

extension StubbedNetwork {
@Suite struct HubClientTests {
    @Test func decodesTheHubsConversationList() async throws {
        let data = try fixture("conversations")
        Stub.handler = { _ in reply(200, data) }
        let cs = try await client().conversations()
        #expect(cs.count == 4)
        #expect(cs[0].subject == "Lease renewal for Maple Street")
        #expect(cs[0].messageCount == 3)
        #expect(cs[0].lastFrom == "Priya Raman")
        #expect(cs[0].participants.contains("Priya Raman"))
        #expect(cs[1].subject == "Café meetup on Saturday")
        #expect(cs[0].lastAt == ISO8601DateFormatter().date(from: "2026-12-15T13:05:00Z"))
        #expect(Stub.seen.last?.value(forHTTPHeaderField: "Authorization") == "Bearer tok")
    }

    @Test func decodesMessagesAndSearchResults() async throws {
        let msgs = try fixture("messages"), found = try fixture("search")
        Stub.handler = { reply(200, $0.url!.path.hasSuffix("search") ? found : msgs) }
        let ms = try await client().messages(conversationID: "x")
        #expect(ms.count == 3)
        #expect(ms[0].body.contains("$2,140"))
        let rs = try await client().search("quokka")
        #expect(rs.count == 1)
        #expect(rs[0].snippet.contains("[quokka]"))
        #expect(Stub.seen.last?.url?.query == "q=quokka")
    }

    @Test func decodesAccountsWithTheirCapabilities() async throws {
        let data = try fixture("accounts")
        Stub.handler = { _ in reply(200, data) }
        let a = try await client().accounts()
        #expect(a.count == 1)
        #expect(a[0].name == "Personal")
        #expect(a[0].capabilities.readOnly)
        #expect(!a[0].capabilities.send)
    }

    @Test func mapsStatusCodesToErrors() async throws {
        for (code, expected) in [(401, HubError.unauthorized), (403, .pairingRejected)] {
            Stub.handler = { _ in reply(code, Data(#"{"error":"nope"}"#.utf8)) }
            await #expect(throws: expected) { try await client().conversations() }
        }
        Stub.handler = { _ in reply(400, Data(#"{"error":"query has no searchable words"}"#.utf8)) }
        await #expect(throws: HubError.badRequest("query has no searchable words")) { try await client().search("!!") }
        Stub.handler = { _ in reply(422, Data(#"{"error":"the mail server rejected the user name or password"}"#.utf8)) }
        await #expect(throws: HubError.accountRejected("the mail server rejected the user name or password")) {
            _ = try await client().addAccount(name: "A", server: "h:143", security: "tls", user: "u", password: "p")
        }
    }

    @Test func pairingSendsCodeAndReturnsToken() async throws {
        Stub.handler = { _ in reply(200, Data(#"{"token":"abc123"}"#.utf8)) }
        let t = try await client(token: nil).pair(code: "0A524-8C503-BDA11", deviceName: "Test Mac")
        #expect(t == "abc123")
        let body = try sentBody()
        #expect(body["code"] as? String == "0A524-8C503-BDA11")
        #expect(body["device_name"] as? String == "Test Mac")
        #expect(Stub.seen.last?.value(forHTTPHeaderField: "Authorization") == nil)
    }

    @Test func revokingThisDeviceCallsTheCurrentDeviceRoute() async throws {
        Stub.handler = { _ in reply(200, Data(#"{"status":"revoked"}"#.utf8)) }
        try await client().revokeThisDevice()
        #expect(Stub.seen.last?.httpMethod == "DELETE")
        #expect(Stub.seen.last?.url?.path == "/v1/devices/current")
    }

    @Test func aRedirectIsRefusedSoTheTokenNeverFollowsIt() async throws {
        Stub.seen = []
        Stub.handler = { _ in (302, Data(), ["Location": "https://elsewhere.example.com/v1/conversations"]) }
        await #expect(throws: HubError.redirected) { try await client().conversations() }
        #expect(Stub.seen.map { $0.url!.host! } == ["hub.example.net"])
    }

    @Test func aPublicCleartextHubIsNotContacted() async throws {
        Stub.seen = []
        await #expect(throws: HubError.insecureTransport("hub.example.net")) { try await client(url: "http://hub.example.net").conversations() }
        #expect(Stub.seen.isEmpty)
    }
}

}

@Suite struct TransportPolicyTests {
    @Test(arguments: ["https://hub.example.net", "http://localhost:8787", "http://127.0.0.1:8787", "http://10.1.2.3", "http://192.168.1.20:8787",
                      "http://172.16.0.5", "http://172.31.255.1", "http://100.101.102.103:8787", "http://mac.tail1234.ts.net:8787", "http://hub.local"])
    func allowed(_ s: String) { #expect(TransportPolicy.allows(URL(string: s)!), "\(s)") }

    @Test(arguments: ["http://hub.example.net", "http://8.8.8.8", "http://172.32.0.1", "http://100.128.0.1", "http://192.169.1.1",
                      "ftp://127.0.0.1", "http://", "hub.example.net", "http://evil.local.example.com"])
    func refused(_ s: String) { #expect(!TransportPolicy.allows(URL(string: s) ?? URL(string: "x:")!), "\(s)") }
}

@Suite struct PairingLinkTests {
    @Test func parsesAPairingLink() {
        let l = PairingLink(string: "switchboard://pair?hub=https%3A%2F%2Fhub.example.net%3A8443&code=0A524-8C503-BDA11")
        #expect(l?.hub.absoluteString == "https://hub.example.net:8443")
        #expect(l?.code == "0A524-8C503-BDA11")
    }

    @Test func rejectsOtherLinks() {
        for s in ["https://hub.example.net", "switchboard://pair?code=X", "switchboard://pair?hub=ftp://h&code=X", "switchboard://pair?hub=https://h&code=",
                  "switchboard://other?hub=https://h&code=X", "", "switchboard://pair?hub=http%3A%2F%2Fhub.example.net&code=X"] {
            #expect(PairingLink(string: s) == nil, "\(s)")
        }
    }

    @Test func readsTheLinkFromAQRPicture() throws {
        let link = "switchboard://pair?hub=http%3A%2F%2F127.0.0.1%3A8787&code=0A524-8C503-BDA11"
        let f = CIFilter(name: "CIQRCodeGenerator")!
        f.setValue(Data(link.utf8), forKey: "inputMessage")
        let img = f.outputImage!.transformed(by: CGAffineTransform(scaleX: 8, y: 8))
        let png = CIContext().pngRepresentation(of: img, format: .RGBA8, colorSpace: CGColorSpaceCreateDeviceRGB())!
        let l = PairingLink(qrImage: png)
        #expect(l?.hub.absoluteString == "http://127.0.0.1:8787")
        #expect(l?.code == "0A524-8C503-BDA11")
    }

    @Test func aPictureWithoutAQRCodeIsRefused() throws {
        let blank = CIImage(color: .white).cropped(to: CGRect(x: 0, y: 0, width: 200, height: 200))
        let png = CIContext().pngRepresentation(of: blank, format: .RGBA8, colorSpace: CGColorSpaceCreateDeviceRGB())!
        #expect(PairingLink(qrImage: png) == nil)
    }
}

// Intent (finding "mac-forget-failure"): the Keychain store reports a deletion it could not do, and treats an
// absent pairing and a deleted one as success. The delete function is injected, so no real Keychain is used.
@Suite struct KeychainClearTests {
    @Test func absentAndDeletedAreSuccessAndAFailureThrows() throws {
        try KeychainStore(delete: { _ in errSecItemNotFound }).clear()
        try KeychainStore(delete: { _ in errSecSuccess }).clear()
        #expect(throws: HubError.self) { try KeychainStore(delete: { _ in errSecAuthFailed }).clear() }
    }
}
