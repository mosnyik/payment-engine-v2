package main

import (
	"net/http"
	"os"

	"github.com/go-chi/chi/v5"
)

func registerDocs(r chi.Router, production bool) {
	specPath := "docs/openapi.yaml"
	if production {
		specPath = "docs/openapi-public.yaml"
	}
	r.Get("/v2/docs", docsUI)
	r.Get("/v2/docs/openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		body, err := os.ReadFile(specPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(body)
	})
}

func docsUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	_, _ = w.Write([]byte(swaggerUIPage))
}

const swaggerUIPage = `<!DOCTYPE html>
<html>
<head>
  <title>Payment Rail v2 API</title>
  <link rel="stylesheet" href="https://unpkg.com/swagger-ui-dist@5/swagger-ui.css">
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
  <script>
    SwaggerUIBundle({
      url: "/v2/docs/openapi.yaml",
      dom_id: "#swagger-ui",
    });
  </script>
</body>
</html>`
