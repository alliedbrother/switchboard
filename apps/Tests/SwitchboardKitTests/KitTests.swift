import Foundation
import Testing
@testable import SwitchboardKit

// Intents: the Mac inbox lists conversations and shows search results from the hub (SCR-34 piece 1).
// Fixtures in Fixtures/ are responses captured from the real hub image reading the local test mailbox.

func fixture(_ name: String) throws -> Data {
    try Data(contentsOf: Bundle.module.url(forResource: name, withExtension: "json", subdirectory: "Fixtures")!)
}

/// Serves canned responses so HubClient is exercised over a real URLSession without a network.
final class Stub: URLProtocol, @unchecked Sendable {
    nonisolated(unsafe) static var handler: ((URLRequest) -> (Int, Data))?
    nonisolated(unsafe) static var seen: [URLRequest] = []
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for r: URLRequest) -> URLRequest { r }
    override func startLoading() {
        Stub.seen.append(request)
        let (code, data) = Stub.handler!(request)
        let resp = HTTPURLResponse(url: request.url!, statusCode: code, httpVersion: nil, headerFields: nil)!
        client?.urlProtocol(self, didReceive: resp, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: data)
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

func client(token: String? = "tok") -> HubClient {
    let cfg = URLSessionConfiguration.ephemeral
    cfg.protocolClasses = [Stub.self]
    return HubClient(baseURL: URL(string: "https://hub.example.net")!, token: token, session: URLSession(configuration: cfg))
}

@Suite(.serialized) struct HubClientTests {
    @Test func decodesTheHubsConversationList() async throws {
        let data = try fixture("conversations")
        Stub.handler = { _ in (200, data) }
        let cs = try await client().conversations()
        #expect(cs.count == 4)
        #expect(cs[0].subject == "Lease renewal for Maple Street")
        #expect(cs[0].messageCount == 3)
        #expect(cs[0].lastFrom == "Priya Raman")
        #expect(cs[1].subject == "Café meetup on Saturday")
        #expect(cs[0].lastAt == ISO8601DateFormatter().date(from: "2026-12-15T13:05:00Z"))
        #expect(Stub.seen.last?.value(forHTTPHeaderField: "Authorization") == "Bearer tok")
    }

    @Test func decodesMessagesAndSearchResults() async throws {
        let msgs = try fixture("messages"), found = try fixture("search")
        Stub.handler = { $0.url!.path.hasSuffix("search") ? (200, found) : (200, msgs) }
        let ms = try await client().messages(conversationID: "x")
        #expect(ms.count == 3)
        #expect(ms[0].body.contains("$2,140"))
        let rs = try await client().search("quokka")
        #expect(rs.count == 1)
        #expect(rs[0].snippet == "See you at the café at noon. Bring the [quokka] sketches!")
        #expect(Stub.seen.last?.url?.query == "q=quokka")
    }

    @Test func mapsStatusCodesToErrors() async throws {
        for (code, expected) in [(401, HubError.unauthorized), (403, .pairingRejected)] {
            Stub.handler = { _ in (code, Data(#"{"error":"nope"}"#.utf8)) }
            await #expect(throws: expected) { try await client().conversations() }
        }
        Stub.handler = { _ in (400, Data(#"{"error":"query has no searchable words"}"#.utf8)) }
        await #expect(throws: HubError.badRequest("query has no searchable words")) { try await client().search("!!") }
    }

    @Test func pairingSendsCodeAndReturnsToken() async throws {
        Stub.handler = { _ in (200, Data(#"{"token":"abc123"}"#.utf8)) }
        let t = try await client(token: nil).pair(code: "0A524-8C503-BDA11", deviceName: "Test Mac")
        #expect(t == "abc123")
        let body = try JSONSerialization.jsonObject(with: Stub.seen.last!.httpBodyStream.map { Data(reading: $0) } ?? Stub.seen.last!.httpBody!) as! [String: String]
        #expect(body["code"] == "0A524-8C503-BDA11")
        #expect(Stub.seen.last?.value(forHTTPHeaderField: "Authorization") == nil)
    }
}

extension Data {
    init(reading s: InputStream) {
        self.init()
        s.open(); defer { s.close() }
        var buf = [UInt8](repeating: 0, count: 1024)
        while s.hasBytesAvailable { let n = s.read(&buf, maxLength: buf.count); if n <= 0 { break }; append(buf, count: n) }
    }
}

@Suite struct PairingLinkTests {
    @Test func parsesAPairingLink() {
        let l = PairingLink(string: "switchboard://pair?hub=https%3A%2F%2Fhub.example.net%3A8443&code=0A524-8C503-BDA11")
        #expect(l?.hub.absoluteString == "https://hub.example.net:8443")
        #expect(l?.code == "0A524-8C503-BDA11")
    }

    @Test func rejectsOtherLinks() {
        for s in ["https://hub.example.net", "switchboard://pair?code=X", "switchboard://pair?hub=ftp://h&code=X", "switchboard://pair?hub=https://h&code=", "switchboard://other?hub=https://h&code=X", ""] {
            #expect(PairingLink(string: s) == nil, "\(s)")
        }
    }
}

struct FakeService: InboxService {
    var convs: [Conversation] = []
    var found: [SearchResult] = []
    var failure: HubError?
    func conversations(limit: Int, offset: Int) async throws -> [Conversation] { if let failure { throw failure }; return convs }
    func messages(conversationID: String) async throws -> [Message] { [] }
    func search(_ q: String) async throws -> [SearchResult] { if let failure { throw failure }; return found }
    func sync() async throws { if let failure { throw failure } }
}

@MainActor @Suite struct InboxModelTests {
    func sample() throws -> [Conversation] {
        try HubClient.decoder.decode(ConversationList.self, from: fixture("conversations")).conversations
    }

    @Test func refreshShowsConversations() async throws {
        let m = InboxModel(service: FakeService(convs: try sample()))
        await m.refresh()
        #expect(m.conversations.count == 4)
        #expect(m.state == .idle)
    }

    @Test func unreachableHubIsAnErrorStateNotABlankList() async {
        let m = InboxModel(service: FakeService(failure: .unreachable("offline")))
        await m.refresh()
        #expect(m.state == .failed("The hub cannot be reached: offline"))
    }

    @Test func revokedDeviceIsFlagged() async {
        let m = InboxModel(service: FakeService(failure: .unauthorized))
        await m.syncAndRefresh()
        #expect(m.unauthorized)
    }

    @Test func blankQueryClearsResultsWithoutAskingTheHub() async throws {
        let hit = SearchResult(conversation: try sample()[0], snippet: "x")
        let m = InboxModel(service: FakeService(found: [hit]))
        m.query = "garage"
        await m.runSearch()
        #expect(m.results.count == 1)
        m.query = "   "
        await m.runSearch()
        #expect(m.results.isEmpty)
    }
}
