import Foundation
import Observation

/// The hub operations the screens need; HubClient provides them and tests stand in with a fake.
public protocol InboxService: Sendable {
    func conversations(account: String?, limit: Int, offset: Int) async throws -> [Conversation]
    func messages(conversationID: String) async throws -> [Message]
    func search(_ query: String) async throws -> [SearchResult]
    func sync() async throws
    func accounts() async throws -> [Account]
    func addAccount(name: String, server: String, security: String, user: String, password: String) async throws -> Account
    func removeAccount(id: String) async throws
    func revokeThisDevice() async throws
}

extension HubClient: InboxService {}

/// One request slot. Only the newest request in a slot may publish a result or an error;
/// a reply to a superseded request is dropped, so the screen never shows stale data.
public struct Slot<Value: Equatable>: Equatable {
    public enum State: Equatable { case idle, loading, failed(String) }
    public var value: Value
    public var state: State = .idle
    var generation = 0
    /// What the value or error answers: the mailbox, query or conversation of the request that produced it.
    var key = ""
    private let empty: Value
    init(_ v: Value) { value = v; empty = v }
    /// A request for another selection starts from nothing, so the old selection's value cannot show.
    mutating func begin(key newKey: String) {
        if key != newKey { value = empty }
        generation += 1
        key = newKey
        state = .loading
    }
}

/// What a screen may show for the selection it is on now.
public struct Shown<Value: Collection & Equatable>: Equatable {
    public let value: Value
    public let state: Slot<Value>.State
    let otherSelection: Bool
    /// True until the current selection has something to show: nothing from an earlier selection ever does.
    public var isPending: Bool { otherSelection || (state == .loading && value.isEmpty) }
}

@MainActor @Observable
public final class InboxModel {
    public private(set) var list = Slot<[Conversation]>([])
    public private(set) var thread = Slot<[Message]>([])
    public private(set) var search = Slot<[SearchResult]>([])
    public private(set) var action = Slot<Int>(0) // sync; the value counts completed syncs
    public private(set) var openConversation: String?
    public private(set) var unauthorized = false
    public var accountFilter: String?
    public var query = ""

    var listKey: String { accountFilter.map { "account:\($0)" } ?? "all" }

    /// The list for the mailbox chosen now. Until its answer arrives this is loading and empty, never the
    /// previous mailbox's conversations or error.
    public var shownList: Shown<[Conversation]> { shown(list, key: listKey, empty: []) }
    /// The results for the query typed now, with the same rule.
    public var shownSearch: Shown<[SearchResult]> { shown(search, key: query, empty: []) }
    /// The thread of `id`, with the same rule.
    public func shownThread(_ id: String) -> Shown<[Message]> { shown(thread, key: id, empty: []) }

    private func shown<V: Collection>(_ slot: Slot<V>, key: String, empty: V) -> Shown<V> {
        slot.key == key ? Shown(value: slot.value, state: slot.state, otherSelection: false) : Shown(value: empty, state: .loading, otherSelection: true)
    }

    public var isSearching: Bool { !query.trimmingCharacters(in: .whitespaces).isEmpty }

    private let service: InboxService
    public init(service: InboxService) { self.service = service }

    private func describe(_ error: Error) -> String { (error as? LocalizedError)?.errorDescription ?? "\(error)" }

    /// Runs `work` in the slot at `kp`; returns the value only if no newer request started meanwhile.
    private func run<V: Equatable, T>(_ kp: ReferenceWritableKeyPath<InboxModel, Slot<V>>, key: String, _ work: () async throws -> T,
                                      apply: (T) -> Void) async {
        self[keyPath: kp].begin(key: key)
        let mine = self[keyPath: kp].generation
        do {
            let result = try await work()
            guard self[keyPath: kp].generation == mine else { return }
            apply(result)
            self[keyPath: kp].state = .idle
        } catch {
            guard self[keyPath: kp].generation == mine, !(error is CancellationError) else { return }
            if let e = error as? HubError, e == .unauthorized { unauthorized = true }
            self[keyPath: kp].state = .failed(describe(error))
        }
    }

    public func refresh() async {
        let filter = accountFilter
        await run(\.list, key: listKey, { [service] in try await service.conversations(account: filter, limit: 100, offset: 0) }) { [self] in
            // A different account may have been chosen while this was in flight.
            if filter == accountFilter { list.value = $0 }
        }
    }

    public func syncAndRefresh() async {
        await run(\.action, key: "", { [service] in try await service.sync() }) { [self] _ in action.value += 1 }
        if case .idle = action.state { await refresh() }
    }

    public func open(_ id: String) async {
        openConversation = id
        thread.value = []
        await run(\.thread, key: id, { [service] in try await service.messages(conversationID: id) }) { [self] in
            if openConversation == id { thread.value = $0 }
        }
    }

    /// Runs the search for the current query; an empty query clears the results without asking the hub.
    public func runSearch() async {
        search.generation += 1 // cancels anything in flight for the previous query
        guard isSearching else { search.value = []; search.state = .idle; search.key = query; return }
        let q = query
        await run(\.search, key: q, { [service] in try await service.search(q) }) { [self] in
            if q == query { search.value = $0 }
        }
    }
}

/// The mailboxes the hub reads, and the form for adding one.
@MainActor @Observable
public final class AccountsModel {
    public private(set) var accounts = Slot<[Account]>([])
    public private(set) var adding = Slot<Int>(0) // value counts accounts added
    public private(set) var unauthorized = false
    private let service: InboxService
    public init(service: InboxService) { self.service = service }

    public func refresh() async {
        accounts.generation += 1
        let mine = accounts.generation
        accounts.state = .loading
        do {
            let found = try await service.accounts()
            guard accounts.generation == mine else { return }
            accounts.value = found
            accounts.state = .idle
        } catch {
            guard accounts.generation == mine, !(error is CancellationError) else { return }
            if let e = error as? HubError, e == .unauthorized { unauthorized = true }
            accounts.state = .failed((error as? LocalizedError)?.errorDescription ?? "\(error)")
        }
    }

    /// Adds a mailbox; the hub checks the login and reads the first mail before it answers.
    @discardableResult
    public func add(name: String, server: String, security: String, user: String, password: String) async -> Bool {
        adding.generation += 1
        let mine = adding.generation
        adding.state = .loading
        do {
            _ = try await service.addAccount(name: name, server: server, security: security, user: user, password: password)
            guard adding.generation == mine else { return false }
            adding.value += 1
            adding.state = .idle
            await refresh()
            return true
        } catch {
            guard adding.generation == mine, !(error is CancellationError) else { return false }
            if let e = error as? HubError, e == .unauthorized { unauthorized = true }
            adding.state = .failed((error as? LocalizedError)?.errorDescription ?? "\(error)")
            return false
        }
    }

    public func remove(_ id: String) async {
        do {
            try await service.removeAccount(id: id)
            await refresh()
        } catch {
            accounts.state = .failed((error as? LocalizedError)?.errorDescription ?? "\(error)")
        }
    }
}
