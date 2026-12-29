import Foundation
import Observation

/// The inbox operations the screens need; HubClient provides them and tests stand in with a fake.
public protocol InboxService: Sendable {
    func conversations(limit: Int, offset: Int) async throws -> [Conversation]
    func messages(conversationID: String) async throws -> [Message]
    func search(_ query: String) async throws -> [SearchResult]
    func sync() async throws
}

extension HubClient: InboxService {}

@MainActor @Observable
public final class InboxModel {
    public enum State: Equatable { case idle, loading, failed(String) }

    public private(set) var conversations: [Conversation] = []
    public private(set) var results: [SearchResult] = []
    public private(set) var messages: [Message] = []
    public private(set) var state: State = .idle
    public private(set) var unauthorized = false
    public var query = ""

    public var isSearching: Bool { !query.trimmingCharacters(in: .whitespaces).isEmpty }

    private let service: InboxService
    public init(service: InboxService) { self.service = service }

    private func run(_ work: () async throws -> Void) async {
        state = .loading
        do {
            try await work()
            state = .idle
        } catch {
            if let e = error as? HubError, e == .unauthorized { unauthorized = true }
            state = .failed((error as? LocalizedError)?.errorDescription ?? "\(error)")
        }
    }

    public func refresh() async {
        await run { conversations = try await service.conversations(limit: 100, offset: 0) }
    }

    public func syncAndRefresh() async {
        await run {
            try await service.sync()
            conversations = try await service.conversations(limit: 100, offset: 0)
        }
    }

    public func open(_ id: String) async {
        await run { messages = try await service.messages(conversationID: id) }
    }

    /// Runs the search for the current query; an empty query clears the results.
    public func runSearch() async {
        guard isSearching else { results = []; return }
        let q = query
        await run {
            let found = try await service.search(q)
            // A slower earlier search must not overwrite a newer query's results.
            if q == query { results = found }
        }
    }
}
