// The hosts of the stand-in domain for the requests that Node itself makes (page.request), as the option
// host-resolver-rules is for the browser's: run.sh loads it with NODE_OPTIONS (FND-658).
import dns from 'node:dns'

const to = (host) => (String(host).endsWith('.self-test.invalid') ? '127.0.0.1' : host)
const { lookup } = dns
const promised = dns.promises.lookup
dns.lookup = (host, ...rest) => lookup(to(host), ...rest)
dns.promises.lookup = (host, ...rest) => promised(to(host), ...rest)
