# web/rpc

[ConnectRPC](https://connectrpc.com) (Connect v2) for an app's servers and clients. Services and clients stay plain generated Connect code. This package decides once what each app would otherwise decide for itself: who may call a method, forged requests, errors, limits, repeated writes, streams and telemetry.

```sh
go get github.com/lowaa/go-server-kit
```

## A server

The schema says who may call each method, with an option the app owns:

```proto
enum Access {
  ACCESS_UNSPECIFIED = 0;
  ACCESS_PUBLIC = 1;
  ACCESS_USER = 2;
  ACCESS_ADMIN = 3;
}
extend google.protobuf.MethodOptions { Access access = 50001; }

service NoteService {
  rpc GetNote(GetNoteRequest) returns (GetNoteResponse) {
    option (access) = ACCESS_USER;
    option idempotency_level = NO_SIDE_EFFECTS;
  }
}
```

```go
users, err := rpc.NewUsers(&rpc.UsersConfig{Verify: verify, Guard: guard, SessionCookie: "notes_session", Scope: tenantScope})
srv, err := rpc.NewServer(&rpc.Config{
	Access: rpc.NewAccess(notesv1.E_Access, map[notesv1.Access]*rpc.Rule{
		notesv1.Access_ACCESS_PUBLIC: rpc.Public(),
		notesv1.Access_ACCESS_USER:   rpc.Authenticated(),
		notesv1.Access_ACCESS_ADMIN:  rpc.Allow(isAdmin), // func(ctx context.Context) error
	}),
	Authenticator: users,
	Errors:        notes.Errors, // rpc.NewErrors(rpc.ErrorCode{Err: ErrNoNote, Code: "no_note", Connect: connect.CodeNotFound})
	Logger:        logHandler,
})
notesv1connect.RegisterNoteServiceHandler(srv.Connect(), &noteService{})
if err := srv.Mount(mux); err != nil { ... }

httpServer := server.New(addr, mux, nil) // web/server
httpServer.OnShutdown(srv.EndStreams)
```

**Closed by default.** `Mount` fails, so the app doesn't start, when a method doesn't have the option, has a value no rule is registered for, streams both ways, or has validation rules that don't compile. The same rules are enforced on each call, however the server is served.

**Who is calling** is decided from the headers, before the request is read. `NewUsers` takes a session cookie or a bearer token, and `authn.UserFromContext` finds the user. `NewBearer` takes tokens alone, for machines. An app with another kind of credential implements `Authenticator`.

**Middleware** in front of it needs an `Unwrap` method on any `http.ResponseWriter` it wraps, or calls have no read or write limit. The server logs an error when that happens.

## Browsers

A browser attaches the session cookie to requests other sites make it send. So **every call a cookie authenticates needs the app's origin and the session's CSRF token** (`authn.BrowserGuard`: `Origin`, or `Referer` when there is none, and `X-CSRF-Token`), whatever its method. A `Public` method behind `NewUsers` needs the origin, as another site could otherwise sign a visitor in to an attacker's account. A bearer token is exempt: a browser never attaches one by itself.

Connect's documentation gives no guidance here, so this is the reasoning:

- **A POST is already hard to forge.** Its content type (`application/proto`, `application/json`) isn't one a form can send, so a script on another site needs a CORS preflight, which this server never grants. That is a side effect of the protocol, though. A CORS middleware added later, or a server that accepts another content type, would undo it without anyone noticing.
- **A GET isn't.** Connect serves a `NO_SIDE_EFFECTS` method by GET, which any page can send with an `<img>`. It can't read the answer, but it can make the server do the work, time it, and use up a rate limit. And the option is a promise by the method's author: one that is wrong, or stops being true, would be an open write.
- **One rule has no exceptions to get wrong.** The client's interceptor adds the token to every call, so exempting reads would save nothing.

GET is the client's choice, and off by default. Leave it off unless a cache needs it: answers to a GET are sent `Cache-Control: no-store` unless the handler says otherwise. A browser sends no `Origin` on a GET to its own site, so the `Referer` is what is checked, and a page served with `Referrer-Policy: no-referrer` can't use it. `same-origin` works.

There are no WebSockets: a page on any site can open one with the user's cookies, without a preflight. Don't mount Connect's option for them.

```ts
const transport = createConnectTransport({
  baseUrl: "/",
  useBinaryFormat: true, // or set AllowJSON on the server
  interceptors: [(next) => (req) => {
    req.header.set("X-CSRF-Token", csrfToken());
    return next(req);
  }],
});
```

## Errors

A handler returns the app's own errors. One registered in `Errors` reaches the caller with its code, and `errors.Is` finds it again in a Go client given the same `Errors`.

| A handler returns | The caller reads |
|---|---|
| a registered error, wrapped or not | its code, and **its own text only**: what wraps it can carry SQL. `ErrorCode.WholeText` sends all of it, for an app that writes every wrapper for its callers |
| `rpc.Refuse(ErrNoNote, "there is no note %s", id)` | that code, and those words |
| `rpc.Invalid(&rpc.FieldError{Field: "email", Rule: "taken", Message: "is already taken"})` | `invalid`, with the fields |
| a `*connect.Error` | it, as it is |
| anything else, a panic, or another service's error | `internal`, and a request id |

The log has the whole error under the same `request_id`, except what could quote the request: a request's own errors are logged by code and rule alone. `err` is logged as the error value, so a `slog.Handler` can find a library's error in it with `errors.As` and leave out what that quotes, as a Postgres error can quote a value: [`logsafe`](../../logsafe/README.md) has one.

Validation rules in the schema ([protovalidate](https://protovalidate.com)) are checked before the handler runs, and answered as `invalid` with a field for each.

**The wire.** Each error has one detail, [`serverkit.rpc.v1.ErrorDetail`](proto/serverkit/rpc/v1/error.proto): `code`, `request_id`, and `fields` of `{field, rule, message}`. `field` is the path in the schema's names (`lines[2].amount`). In TypeScript, generate it from that file (don't generate Go from a copy: two of one message in a program is a panic at startup):

```ts
import { ConnectError } from "@connectrpc/connect";
import { ErrorDetailSchema } from "./gen/serverkit/rpc/v1/error_pb";

export function readError(err: unknown) {
  const e = ConnectError.from(err);
  const detail = e.findDetails(ErrorDetailSchema)[0];
  return {
    code: detail?.code ?? "",          // match on this, never on the text
    requestId: detail?.requestId ?? "", // show it with "internal"
    message: e.rawMessage,
    fields: new Map(detail?.fields.map((f) => [f.field, f.message])),
  };
}
```

No detail means the answer wasn't the server's: the network, or a proxy.

## Limits

`Limits` bound each call, and `LimitsFor` one method's. Zero is the default, never "no limit".

| | Default | |
|---|---|---|
| `MaxMessage` | 4 MiB | each message received, compressed and not |
| `Read` | 10 s | for the request to arrive, or a stream's next message |
| `Handle` | 30 s | for a call to be answered: its context ends |
| `Write` | 30 s | for the answer to be taken, or a stream's next message |

They replace the `http.Server`'s own for these calls, and a stream's are on only while a message is being read or written. That is why a quiet stream outlives them all, and still can't be held open by a caller who stopped reading.

## Repeated writes

Mark a method that changes nothing `NO_SIDE_EFFECTS`: it is safe to send again. Give any other a `string request_id`, which the client sets once per write (`rpc.NewRequestID()`) and sends again unchanged when it had no answer:

```go
func (s *noteService) CreateNote(ctx context.Context, req *notesv1.CreateNoteRequest) (res *notesv1.CreateNoteResponse, err error) {
	err = engine.InTx(ctx, s.db, func(tx engine.Tx) error { // db/engine
		res, err = rpc.Once(ctx, s.writes(tx), callerID(ctx), req, func(ctx context.Context) (*notesv1.CreateNoteResponse, error) {
			return s.create(ctx, tx, req)
		})
		return err
	})
	return res, err
}
```

A repeat gets the first one's answer. A different write under the same id is `ErrRequestReused`. The app keeps them, by implementing `WriteStore` in the write's own transaction, for as long as its clients may retry.

## Version skew

A field the server doesn't know is ignored, as Protobuf does. `RefuseUnknownFields` refuses the request instead, naming the field (its number, in binary).

- **Turn it on** when clients are upgraded separately from the server, and a dropped field could change what a call does: `only_mine`, say, on a delete. A command-line tool or another service is one.
- **Leave it off** for a browser app served with its API. An open tab is older than the server, never newer, except during a rolling deploy, when a new page may reach an old replica: refusing would show those users errors for a field that is most likely cosmetic. Deploy a server that knows the field before the page that needs it.

JSON is off unless `AllowJSON`: binary can carry what the server doesn't know, and is smaller. It is there for an app that wants to read its calls in the browser's tools.

## Server streams

```go
func (s *noteService) WatchNotes(ctx context.Context, req *notesv1.WatchNotesRequest, stream notesv1connect.NoteServiceWatchNotesServerStream) error {
	cursor := req.GetCursor()
	return rpc.ServeFeed(ctx, stream.Send, &rpc.Feed[*notesv1.WatchNotesResponse]{
		Heartbeat: func() *notesv1.WatchNotesResponse { ... },
		Next: func(ctx context.Context) ([]*notesv1.WatchNotesResponse, <-chan struct{}, error) {
			wake := s.changed() // before reading, so nothing falls between
			batch, next, err := s.since(ctx, cursor)
			cursor = next
			return batch, wake, err
		},
	})
}
```

- **Heartbeats** every 15 seconds of silence, the first at once.
- **Resuming.** Each message carries the cursor to continue from, and the request has the last one the client saw. Answer `ErrInvalidCursor` to one that is too old. In Go, `rpc.Follower` opens a lost feed again, and counts one that goes silent as lost. A browser does the same in a loop.
- **Signing out.** Every stream's caller is admitted again each `Recheck` (15 seconds), rule and all, so a stream outlives a sign-out by that at most, as long as `Verify` looks the session up. A verifier that only checks a token's signature ends it when the token expires.
- **Shutting down.** `EndStreams` ends them with `ErrStopping`, which a client answers by opening again. Uploads are left to finish.

A stream that was cut short always ends in an error, whatever its handler returned, so a client never takes it for finished.

## Telemetry

Each call is a span, a duration metric ([otelconnect](https://github.com/connectrpc/otelconnect-go)) and a log line, on the global OpenTelemetry providers unless `Config` has others. None has message contents or headers. The log's context is the call's, so a handler that reads the user or the trace from it can add them.

## A client

```go
c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: httpClient, URL: "https://notes.example", Errors: notes.Errors, Token: token})
notes := notesv1connect.NewNoteServiceClient(c)
```

A call takes as long as its context allows.

## Testing an app

`rpctest.NewClient` calls a server in the same process. `rpctest.AssertAccess` walks every method and proves that each kind of caller is refused what it should be, before its request is read, and admitted to the rest. A method added later is checked from the start. `rpctest.AssertBrowser` proves the browser rule on each.

```go
app := &rpctest.App{Server: srv, Handler: handler, Origin: "https://notes.example"}
rpctest.AssertAccess(t, app,
	&rpctest.Caller{Name: "nobody", May: rpctest.Methods(notesv1.E_Access, notesv1.Access_ACCESS_PUBLIC)},
	&rpctest.Caller{Name: "a user", Header: bearer(user), May: rpctest.Methods(notesv1.E_Access, notesv1.Access_ACCESS_PUBLIC, notesv1.Access_ACCESS_USER)},
)
rpctest.AssertBrowser(t, app, &rpctest.Browser{SessionCookie: "notes_session", Credentials: creds,
	May: rpctest.Methods(notesv1.E_Access, notesv1.Access_ACCESS_USER)})
```

## Schema rules

Copy [`buf.yaml`](buf.yaml) and [`buf.gen.yaml`](buf.gen.yaml), and check both rules before merging:

```sh
buf lint                                                        # STANDARD
buf breaking --against '.git#branch=origin/main,subdir=<dir>'   # nothing breaks a client built from main
```

- **Names.** Package `notes.v1`, service `NoteService`, methods `GetNote`, `ListNotes`, `CreateNote`, `WatchNotes`, each with its own `...Request` and `...Response`. An enum's zero is `..._UNSPECIFIED`.
- **Change by adding.** A field that goes is `reserved`. What can't be added is a `v2` package.
- **Pages.** A list takes `int32 page_size` and `string page_token`, and answers with `string next_page_token`, empty on the last. The server caps the size, and the token is opaque to the client.
- **Streams** call the same thing a `cursor`, and carry it on every message.
- **Writes** have `string request_id = 1`.
- **Rules** a client can be told about go in the schema, with protovalidate. What needs the database is the handler's `rpc.Invalid`.

## Dependencies

| | Licence | State |
|---|---|---|
| `connectrpc.com/connect/v2` | Apache-2.0 | stable |
| `connectrpc.com/otelconnect` | Apache-2.0 | before 1.0, so no type of it is in this package's API. It brings Connect v1 along, unused |
| `buf.build/go/protovalidate` | Apache-2.0 | stable. Used directly: `connectrpc.com/validate` is a few lines over it, and marked unstable |

Linking this package, even for a client alone, adds about 1 ms to a program's start and 10 MB to its size, most of it protovalidate and what it brings.

## Tests

`go test ./web/rpc/...` from the repo root; no Docker. The tests serve the schema in `internal/testproto`. `./generate.sh` lints the schema and regenerates its Go. [`CONTRIBUTING.md`](../../CONTRIBUTING.md) has the rest.
