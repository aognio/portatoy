![Portatoy shield](assets/images/portatoy-shield-1024x1024.png)

# Portatoy

Portatoy is a minimal authentication proxy written in Go. It reads a single config file, listens on one address, proxies to one upstream, and enforces simple bearer-token authentication with optional fixed-window rate limits.

It is intentionally small and opinionated. Changes require a process restart.

## Build

```bash
go build -o portatoy .
```

## Run

```bash
./portatoy --config example.conf
```

Optional flags:
- `--config` (required) path to the config file
- `--verbose` enables basic request/auth/error logs
- `--help`

If `--config` is missing or unreadable, Portatoy exits with an error.

## Configuration

Portatoy reads exactly one line-based config file.

Rules:
- One directive per line
- Whitespace-separated tokens
- `#` starts a comment
- Empty lines are ignored
- No blocks or nesting
- Unknown directives are errors
- Duplicate directives are errors

### Directives

#### `errors`

```conf
errors json
```

- Optional
- Values: `json` or `html`
- Controls the response body and `Content-Type` for local errors (auth, rate limit, upstream failure)
- Default: `json`

#### `listen`

```conf
listen 127.0.0.1:8080
```

- Exactly one required
- Format: `<ip>:<port>`
- IP must be a literal IPv4 or IPv6 address

#### `upstream`

```conf
upstream http://127.0.0.1:11434
```

- Exactly one required
- Must be a valid `http` or `https` URL (HTTPS upstreams are supported)

#### `rate` (global default)

```conf
rate 60/m
```

- Optional
- Format: `<number>/<unit>`
- Units: `s`, `m`, `h`
- Applies only if a token does not define its own rate
- If omitted, no global rate limiting is applied

#### `token`

```conf
token <token_value> [rate]
```

Examples:

```conf
token ptoy_dev_123 10/m
token ptoy_embed_456
token ptoy_admin_789 none
```

Rules:
- `<token_value>` is the literal bearer token string
- `[rate]` is optional
- `[rate]` can be `<number>/<unit>` or `none` for unlimited
- If `[rate]` is omitted, the token inherits the global rate

## Authentication

Request handling flow:
1. Read `Authorization` header
2. Require `Authorization: Bearer <token>`
3. Missing or malformed header returns `401 Unauthorized`
4. Unknown token returns `403 Forbidden`
5. Apply rate limiting if configured
6. Rate exceeded returns `429 Too Many Requests`
7. Otherwise, proxy the request to the upstream

Auth and rate-limit errors include a small response body. The body format is controlled by the `errors` directive.

Portatoy does not mutate headers, except the standard `Host` behavior from Go’s reverse proxy.

## Rate Limiting

- In-memory only
- Per-token counters
- Fixed window
- Reset on process restart

Examples:
- `rate 60/m` means 60 requests per minute
- `token abc * none` means unlimited for that token
- A token with no rate uses the global rate, if present

## Logging

Default logging is minimal. With `--verbose`, Portatoy logs:
- Incoming requests
- Auth failures
- Upstream errors

Bearer tokens are never logged.

## Error Handling

Portatoy fails fast on configuration errors. Examples:
- Duplicate directives
- Unknown directives
- Invalid listen address
- Invalid upstream URL
- Invalid rate syntax

## Example Config

See `example.conf` for a working configuration.

```conf
listen 127.0.0.1:8080
upstream http://127.0.0.1:11434
errors json
rate 60/m

token ptoy_dev_123 10/m
token ptoy_embed_456
token ptoy_admin_789 none
```

## Request Example

```bash
curl -H "Authorization: Bearer ptoy_dev_123" \
  http://127.0.0.1:8080/chat
```

## Notes

- Portatoy is a developer tool, not production infrastructure.
- Changes to the config file require a process restart.
