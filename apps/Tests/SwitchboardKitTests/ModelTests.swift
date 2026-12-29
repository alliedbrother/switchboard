import Foundation
import Testing
@testable import SwitchboardKit

// Intent: the inbox never shows a superseded result or error, and each failure shows only where it happened.

/// Lets a test hold chosen requests until it releases them, so ordering is exact and no test sleeps.
/// A request nobody held passes straight through, so a regression that makes an unexpected request fails
/// its assertion instead of waiting on a gate nobody opens.
actor Gate {
    private var held: Set<String> = []
    private var waiting: [String: CheckedContinuation<Void, Never>] = [:]
    func hold(_ keys: String...) { held.formUnion(keys) }
    func wait(_ key: String) async {
        guard held.contains(key) else { return }
        await withCheckedContinuation { waiting[key] = $0 }
    }
    func release(_ key: String) { held.remove(key); waiting.removeValue(forKey: key)?.resume() }
    func isWaiting(_ key: String) -> Bool { waiting[key] != nil }
}

actor Counter { var n = 0; func bump() { n += 1 } }

struct FakeService: InboxService {
    var gate = Gate()
    var searches = Counter()
    var convs: @Sendable (String?) throws -> [Conversation] = { _ in [] }
    var found: @Sendable (String) throws -> [SearchResult] = { _ in [] }
    var msgs: @Sendable (String) throws -> [Message] = { _ in [] }
    var syncFailure: HubError?
    var accountList: [Account] = []
    var addFailure: HubError?

    func conversations(account: String?, limit: Int, offset: Int) async throws -> [Conversation] {
        await gate.wait("list:\(account ?? "all")")
        return try convs(account)
    }
    func messages(conversationID: String) async throws -> [Message] { await gate.wait("open:\(conversationID)"); return try msgs(conversationID) }
    func search(_ q: String) async throws -> [SearchResult] { await searches.bump(); await gate.wait("search:\(q)"); return try found(q) }
    func sync() async throws { if let syncFailure { throw syncFailure } }
    func accounts() async throws -> [Account] { accountList }
    func addAccount(name: String, server: String, security: String, user: String, password: String) async throws -> Account {
        if let addFailure { throw addFailure }
        return accountList[0]
    }
    func removeAccount(id: String) async throws {}
    func revokeThisDevice() async throws {}
}

func decode<T: Decodable>(_ type: T.Type, _ name: String) throws -> T { try HubClient.decoder.decode(type, from: fixture(name)) }

@MainActor @Suite struct InboxModelTests {
    func sample() throws -> [Conversation] { try decode(ConversationList.self, "conversations").conversations }

    func open(_ s: FakeService, _ keys: String...) async { for k in keys { await s.gate.release(k) } }

    @Test func refreshShowsConversations() async throws {
        let all = try sample()
        let s = FakeService(convs: { _ in all })
        await open(s, "list:all")
        let m = InboxModel(service: s)
        await m.refresh()
        #expect(m.list.value.count == 4)
        #expect(m.list.state == .idle)
    }

    @Test func unreachableHubIsAnErrorStateNotABlankList() async throws {
        let s = FakeService(convs: { _ in throw HubError.unreachable("offline") })
        await open(s, "list:all")
        let m = InboxModel(service: s)
        await m.refresh()
        #expect(m.list.state == .failed("The hub cannot be reached: offline"))
    }

    @Test func revokedDeviceIsFlagged() async {
        let s = FakeService(syncFailure: .unauthorized)
        let m = InboxModel(service: s)
        await m.syncAndRefresh()
        #expect(m.unauthorized)
    }

    @Test func blankQueryClearsResultsAndNeverAsksTheHub() async throws {
        let hit = SearchResult(conversation: try sample()[0], snippet: "x")
        let s = FakeService(found: { _ in [hit] })
        await open(s, "search:garage")
        let m = InboxModel(service: s)
        m.query = "garage"
        await m.runSearch()
        #expect(m.search.value.count == 1)
        #expect(await s.searches.n == 1)
        m.query = "   "
        await m.runSearch()
        #expect(m.search.value.isEmpty)
        #expect(await s.searches.n == 1, "a blank query must not reach the hub")
    }

    @Test func aSlowEarlierSearchCannotReplaceANewerQuerysResults() async throws {
        let cs = try sample()
        let s = FakeService(found: { q in q == "ga" ? [SearchResult(conversation: cs[0], snippet: "old")] : [SearchResult(conversation: cs[1], snippet: "new")] })
        let m = InboxModel(service: s)
        m.query = "ga"
        await s.gate.hold("search:ga")
        let slow = Task { await m.runSearch() }
        while !(await s.gate.isWaiting("search:ga")) { await Task.yield() }
        m.query = "garage"
        await s.gate.release("search:garage")
        await m.runSearch()
        await s.gate.release("search:ga")
        await slow.value
        #expect(m.search.value.map(\.snippet) == ["new"])
        #expect(m.search.state == .idle)
    }

    @Test func aSupersededSearchErrorIsNeverShown() async throws {
        let cs = try sample()
        let s = FakeService(found: { q in
            if q == "ga" { throw HubError.unreachable("late failure") }
            return [SearchResult(conversation: cs[1], snippet: "new")]
        })
        let m = InboxModel(service: s)
        m.query = "ga"
        await s.gate.hold("search:ga")
        let slow = Task { await m.runSearch() }
        while !(await s.gate.isWaiting("search:ga")) { await Task.yield() }
        m.query = "garage"
        await s.gate.release("search:garage")
        await m.runSearch()
        await s.gate.release("search:ga")
        await slow.value
        #expect(m.search.state == .idle)
        #expect(m.search.value.count == 1)
    }

    @Test func clearingTheQueryDropsASearchStillInFlight() async throws {
        let cs = try sample()
        let s = FakeService(found: { _ in [SearchResult(conversation: cs[0], snippet: "late")] })
        let m = InboxModel(service: s)
        m.query = "ga"
        await s.gate.hold("search:ga")
        let slow = Task { await m.runSearch() }
        while !(await s.gate.isWaiting("search:ga")) { await Task.yield() }
        m.query = ""
        await m.runSearch()
        await s.gate.release("search:ga")
        await slow.value
        #expect(m.search.value.isEmpty)
    }

    @Test func openingAnotherConversationKeepsOnlyItsMessages() async throws {
        let ms = try decode(MessageList.self, "messages").messages
        let s = FakeService(msgs: { id in id == "A" ? [ms[0]] : Array(ms.dropFirst()) })
        let m = InboxModel(service: s)
        await s.gate.hold("open:A")
        let first = Task { await m.open("A") }
        while !(await s.gate.isWaiting("open:A")) { await Task.yield() }
        await s.gate.release("open:B")
        await m.open("B")
        await s.gate.release("open:A")
        await first.value
        #expect(m.openConversation == "B")
        #expect(m.thread.value.count == 2)
    }

    // Intent (finding "mac-view-results-keyed-by-selection"): between choosing something new and its answer,
    // the screen shows nothing from the previous query, mailbox or conversation, and no earlier error.
    @Test func theQueryTypedNowNeverShowsThePreviousQuerysResults() async throws {
        let cs = try sample()
        let s = FakeService(found: { q in q == "ga" ? [SearchResult(conversation: cs[0], snippet: "old")] : [SearchResult(conversation: cs[1], snippet: "new")] })
        let m = InboxModel(service: s)
        m.query = "ga"
        await m.runSearch()
        #expect(m.shownSearch.value.map(\.snippet) == ["old"])
        m.query = "gar" // typed, but its request has not started: the debounce
        #expect(m.shownSearch.value.isEmpty)
        #expect(m.shownSearch.isPending)
        await s.gate.hold("search:gar")
        let inFlight = Task { await m.runSearch() }
        while !(await s.gate.isWaiting("search:gar")) { await Task.yield() }
        #expect(m.shownSearch.value.isEmpty && m.shownSearch.isPending, "while loading")
        await s.gate.release("search:gar")
        await inFlight.value
        #expect(m.shownSearch.value.map(\.snippet) == ["new"])
        #expect(!m.shownSearch.isPending)
    }

    @Test func aSearchErrorBelongsOnlyToItsOwnQuery() async throws {
        let s = FakeService(found: { q in if q == "ga" { throw HubError.unreachable("offline") }; return [] })
        let m = InboxModel(service: s)
        m.query = "ga"
        await m.runSearch()
        #expect(m.shownSearch.state == .failed("The hub cannot be reached: offline"))
        m.query = "gar"
        #expect(m.shownSearch.state == .loading, "the old query's error must not show for the new one")
    }

    @Test func theMailboxChosenNowNeverShowsThePreviousMailboxsConversations() async throws {
        let all = try sample()
        let s = FakeService(convs: { acct in acct == "a1" ? [all[0]] : all })
        let m = InboxModel(service: s)
        await m.refresh()
        #expect(m.shownList.value.count == 4)
        m.accountFilter = "a1"
        #expect(m.shownList.value.isEmpty && m.shownList.isPending)
        await m.refresh()
        #expect(m.shownList.value.count == 1)
    }

    @Test func theConversationSelectedNowNeverShowsThePreviousThread() async throws {
        let ms = try decode(MessageList.self, "messages").messages
        let s = FakeService(msgs: { id in id == "A" ? [ms[0]] : Array(ms.dropFirst()) })
        let m = InboxModel(service: s)
        await m.open("A")
        #expect(m.shownThread("A").value.count == 1)
        #expect(m.shownThread("B").value.isEmpty && m.shownThread("B").isPending)
    }

    @Test func aFailedThreadDoesNotBlankTheConversationList() async throws {
        let all = try sample()
        let s = FakeService(convs: { _ in all }, msgs: { _ in throw HubError.server(500, "boom") })
        await open(s, "list:all", "open:A")
        let m = InboxModel(service: s)
        await m.refresh()
        await m.open("A")
        #expect(m.list.value.count == 4)
        #expect(m.list.state == .idle)
        #expect(m.thread.state == .failed("The hub answered 500: boom"))
    }

    @Test func aFailedSyncKeepsTheListAndIsScopedToTheAction() async throws {
        let all = try sample()
        let s = FakeService(convs: { _ in all }, syncFailure: .unreachable("offline"))
        await open(s, "list:all")
        let m = InboxModel(service: s)
        await m.refresh()
        await m.syncAndRefresh()
        #expect(m.list.value.count == 4)
        #expect(m.list.state == .idle)
        #expect(m.action.state == .failed("The hub cannot be reached: offline"))
    }

    @Test func switchingAccountShowsOnlyThatAccountsList() async throws {
        let all = try sample()
        let s = FakeService(convs: { acct in acct == "a1" ? [all[0]] : all })
        await open(s, "list:all", "list:a1")
        let m = InboxModel(service: s)
        let slowAll = Task { await m.refresh() }
        await slowAll.value
        m.accountFilter = "a1"
        await m.refresh()
        #expect(m.list.value.count == 1)
    }
}

@MainActor @Suite struct AccountsModelTests {
    func one() throws -> [Account] { try decode(AccountList.self, "accounts").accounts }

    @Test func addingAnAccountRefreshesTheList() async throws {
        let m = AccountsModel(service: FakeService(accountList: try one()))
        let ok = await m.add(name: "Personal", server: "h:143", security: "tls", user: "u", password: "p")
        #expect(ok)
        #expect(m.accounts.value.count == 1)
        #expect(m.adding.value == 1)
    }

    @Test func aRejectedPasswordIsShownOnTheFormNotAsAnEmptyList() async throws {
        let msg = "the mail server rejected the user name or password"
        let m = AccountsModel(service: FakeService(accountList: try one(), addFailure: .accountRejected(msg)))
        let ok = await m.add(name: "Personal", server: "h:143", security: "tls", user: "u", password: "bad")
        #expect(!ok)
        #expect(m.adding.state == .failed(msg))
        #expect(m.accounts.state == .idle)
    }
}
