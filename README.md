# HashNut Demo Shop (Go)

A demo merchant application demonstrating how to integrate with HashNut Payment API (V4) using the [hashnut-sdk-go](https://github.com/nuttybounty/hashnut-sdk-go) (v4). Supports multi-chain payment (ERC20 / TRC20).

## Tech Stack

- **Backend**: Go + Gin
- **Database**: PostgreSQL
- **Payment**: [HashNut Go SDK](https://github.com/nuttybounty/hashnut-sdk-go) (V4)
- **Frontend**: [hashnut-demo-web](https://github.com/nuttybounty/hashnut-demo-web) (React + TypeScript)

## Prerequisites

- Go 1.21+
- PostgreSQL 14+
- Node.js 18+ (for frontend)
- A HashNut merchant account with API Key
- ngrok (for local development callback)

## Quick Start

### 1. Clone

```bash
git clone https://github.com/nuttybounty/hashnut-demo-go.git
cd hashnut-demo-go
```

### 2. Create Database

```bash
psql -U postgres -c "CREATE DATABASE demo_shop;"
```

### 3. Configure Seed Data

Edit `migrate.sql` to fill in your API credentials:

```sql
INSERT INTO t_hashnut_api_key (block_chain, splitter, access_key_id, secret_key) VALUES
    ('ETH',  '0x...your-eth-splitter...', 'your-access-key-id', 'your-secret-key'),
    ('TRON', 'T...your-tron-splitter',    'your-access-key-id', 'your-secret-key');
```

Then run:

```bash
psql -U postgres -d demo_shop -f migrate.sql
```

### 4. Configure

Edit `etc/application.yaml`:

```yaml
server:
  port: 1800

database:
  host: "localhost"
  port: 5432
  user: "postgres"
  password: "postgres"
  dbname: "demo_shop"
  sslmode: "disable"

hashnut:
  testMode: false    # true = testnet, false = production
  baseURL: ""        # empty = default; for a local payment backend use http://localhost:3022/api/v4.0.0
                     # (the SDK derives the v4.1 URL /api/v4.1.0 from it)        # Leave empty for default
```

### 5. Run Backend

```bash
go run main.go
```

The server starts on `http://localhost:1800`.

### 6. Run Frontend

```bash
git clone https://github.com/nuttybounty/hashnut-demo-web.git
cd hashnut-demo-web
npm install
npm run dev
```

The frontend starts on `http://localhost:5173` and proxies `/api` to `localhost:1800`.

Open `http://localhost:5173` in your browser.

## Local Development with ngrok

For HashNut backend to send payment notifications to your local machine, use ngrok:

### 1. Start ngrok

```bash
ngrok http 1800
```

This gives you a public URL like `https://xxxxx.ngrok-free.dev`.

### 2. Configure HashNut API Key

In your HashNut merchant dashboard, set:

| Field | Local Development | Production |
|-------|-------------------|------------|
| notifyURL | `https://xxxxx.ngrok-free.dev/api/notify` | `https://your-domain.com/api/notify` |
| callbackURL | `http://localhost:5173/payment-result` | `https://your-domain.com/payment-result` |

- **notifyURL**: Backend webhook — must be publicly accessible, use ngrok URL
- **callbackURL**: Frontend redirect after payment — use `localhost:5173` for local dev (browser redirect, no public access needed)

### 3. Payment Flow (Local Dev)

```
Browser (localhost:5173)
  -> Click "Pay with Crypto"
  -> POST /api/orders (proxied to localhost:1800)
  -> Redirect to the HashNut payment page (the payUrl from the v4.1 create response, pointing to /checkout)
  -> User pays on-chain
  -> HashNut backend sends notification to ngrok URL -> localhost:1800/api/notify
  -> HashNut frontend redirects to http://localhost:5173/payment-result?state=4&...
  -> Frontend shows payment success
```

## API Endpoints

| Method | Path | Description |
|--------|------|-------------|
| GET | `/api/products` | List all products |
| GET | `/api/chains` | List supported chains + coins (from DB) |
| GET | `/api/checkout-pages?blockChain=ETH` | Checkout pages available to the merchant on that chain (v4.1, see below) |
| POST | `/api/orders` | Create order `{productId, blockChain, tokenSymbol, checkoutPage?, pageParams?}` |
| GET | `/api/orders/:id` | Query order status |
| POST | `/api/orders/:id/confirm` | Submit payment tx hash `{payTxId}` |
| POST | `/api/notify` | HashNut payment result webhook |

## v4.1 and Custom Checkout Pages

The shop creates orders with the HashNut **v4.1** API (SDK `CreateOrderV41` / `QueryOrderV41`):

- The response always contains `payUrl` (the HashNut `/checkout` page); just redirect the buyer to it.
- You can choose a checkout page with `checkoutPage` (e.g. `card` = Banxa card payment) and pass `pageParams`:

  ```bash
  curl -X POST http://localhost:1800/api/orders -H 'Content-Type: application/json' \
    -d '{"productId":1,"blockChain":"TRON","tokenSymbol":"usdt","checkoutPage":"card","pageParams":{"defaultFiat":"EUR"}}'
  ```

- Without `checkoutPage`, the merchant's default page is used, or the built-in HashNut crypto page if there is none.
- An unknown or disabled `checkoutPage` makes order creation fail — it never falls back to the default page. List valid codes with
  `GET /api/checkout-pages?blockChain=...`; pages are configured by HashNut on request.

> Until the new SDK version is released, `go.mod` uses `replace` to point at a local `../payment-sdk-go` (on the `feature/custom-checkout-page` branch). Remove it and bump the version once the SDK is released.

## Handling Payment Notifications

`POST /api/notify` (`internal/notify/notify.go`) follows the recommended flow:

1. **Verify the signature**: `base64(HMAC-SHA256(secretKey, uuid + timestamp + raw body))`, taken from the headers
   `hashnut-webhook-uuid`, `hashnut-webhook-timestamp` and `hashnut-webhook-sign`. Always use the raw body bytes.
2. **Don't rely on `state`**: v4.1 notifications carry only `payOrderId`, `merchantOrderId` and `accessSign`; the shop always queries the order.
3. **Reply**: plain text `success` once processed. If it cannot be processed right now (query or DB failure), reply **HTTP 500** so HashNut retries;
   an HTTP 200 whose body is not `success` is treated as a final failure and not retried.

## Database Schema

| Table | Description |
|-------|-------------|
| `t_coin_info` | Supported blockchain + token configurations |
| `t_hashnut_api_key` | Splitter address + API credentials per blockchain |
| `products` | Demo products (price only, no blockchain/token binding) |
| `orders` | Orders with user-selected blockchain + token |

## Project Structure

```
hashnut-demo-go/
├── main.go                  # Entry point, Gin router setup
├── etc/application.yaml     # Runtime configuration
├── migrate.sql              # Database schema + seed data
└── internal/
    ├── config/config.go     # Config loading (testMode + baseURL only)
    ├── model/model.go       # Product, Order, CoinInfo, ApiKeyInfo
    ├── store/store.go       # PostgreSQL operations
    ├── handler/handler.go   # API handlers (SDK client cached per secretKey)
    └── notify/notify.go     # HashNut webhook handler
```

## License

MIT
