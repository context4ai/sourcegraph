package httpserver

// RobotsTxt keeps crawlers to the landing pages: code views, search results
// and the APIs they call are per-commit and endless for a crawler.
const RobotsTxt = `User-agent: *
Disallow: /sourcegraph/code
Disallow: /sourcegraph/?
Disallow: /sourcegraph/v1/
Disallow: /sourcegraph/api/
Disallow: /sourcegraph/auth/
Disallow: /sourcegraph/mcp
Disallow: /sourcegraph/repo?
Allow: /
`
