# Getting Started

## Installation

OniWorks requires Go 1.25 or later (`go.mod` uses `go 1.25.0`).

```bash
go install github.com/onipixel/oniworks/cmd/oni@latest
```

## Create a Project

```bash
oni new my-app             # API-only
oni new my-app --frontend  # with Vite + TypeScript + Tailwind CSS
```

This scaffolds:

```
my-app/
├── main.go
├── .env
├── config/app.yaml
├── app/
│   ├── http/
│   │   ├── controllers/
│   │   └── middleware/
│   ├── models/
│   ├── jobs/
│   └── policies/
├── database/
│   ├── migrations/
│   └── seeders/
├── storage/
│   ├── app/
│   └── logs/
└── tests/
```

With `--frontend` you also get:

```
├── resources/
│   ├── ts/app.ts
│   └── css/app.css
├── vite.config.ts
├── tailwind.config.ts
├── tsconfig.json
└── package.json
```

## First App

```go
package main

import (
    "log"

    "github.com/onipixel/oniworks/framework/app"
    onihttp "github.com/onipixel/oniworks/framework/http"
    "github.com/onipixel/oniworks/framework/middleware"
    "github.com/onipixel/oniworks/framework/routing"
)

func main() {
    oni := app.New()
    oni.Load(".env", "config/app.yaml")

    oni.Use(
        middleware.Logger(),
        middleware.Recovery(),
        middleware.CORS(),
    )

    oni.Route(func(r *routing.Router) {
        r.Get("/", func(c *onihttp.Context) error {
            return c.JSON(200, map[string]any{
                "message": "Hello from OniWorks!",
            })
        })
    })

    if err := oni.Serve(); err != nil {
        log.Fatal(err)
    }
}
```

## Development Server

```bash
oni serve            # uses Air for hot-reload if installed
go install github.com/air-verse/air@latest
```

## Environment

The generated `main.go` calls `oni.Load(".env", "config/app.yaml")`, which reads
`.env` into the process environment and `config/app.yaml` into config keys.
The two are separate: a value in `.env` does not override a key in the YAML
file. The generated `.env`:

```env
APP_NAME=MyApp
APP_ENV=local
APP_KEY=generate-with-oni-key-generate
APP_URL=http://localhost:8080

DB_DRIVER=postgres
DB_HOST=127.0.0.1
DB_PORT=5432
DB_NAME=myapp
DB_USER=postgres
DB_PASSWORD=secret
```

Generate a secure APP_KEY:

```bash
oni key:generate
```
