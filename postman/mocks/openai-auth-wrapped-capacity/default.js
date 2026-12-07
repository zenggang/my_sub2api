const http = require('node:http');

// Reproduce the observed provider envelope using synthetic account labels only.
const requests = [];
http.createServer((req, res) => {
  if (req.method === 'GET' && req.url === '/_requests') {
    res.writeHead(200, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify(requests));
    return;
  }
  if (req.method !== 'POST' || req.url !== '/backend-api/codex/responses') {
    res.writeHead(501);
    res.end('Endpoint outside this fixture contract');
    return;
  }
  const body = typeof req.body === 'string' ? JSON.parse(req.body) : req.body;
  const model = body.model;
  const account = req.headers.authorization === 'Bearer fixture-account-a' ? 'a' : 'b';
  const attempt = requests.filter(row => row.model === model && row.account === account).length + 1;
  const genuineAuth = model.includes('genuine-auth') && account === 'a';
  const capacity = model.includes('recover') && attempt === 1 ||
    model.includes('exhaust') && account === 'a';
  const status = genuineAuth || capacity ? 401 : 200;
  requests.push({ model, account, attempt, status, at: Date.now() });
  if (status === 401) {
    res.writeHead(401, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ error: {
      type: 'authentication_error',
      code: genuineAuth ? 'invalid_api_key' : null,
      message: genuineAuth ? 'Invalid or expired token' :
        'authentication failed (status=503): {"error":"Too many concurrent requests"}',
    } }));
    return;
  }
  res.writeHead(200, { 'Content-Type': 'text/event-stream' });
  res.write('data: ' + JSON.stringify({
    type: 'response.output_text.delta', delta: 'Recovered',
  }) + '\n\n');
  res.end('data: ' + JSON.stringify({
    type: 'response.completed',
    response: {
      id: 'resp_capacity_fixture', object: 'response', status: 'completed', model,
      output: [{ type: 'message', role: 'assistant', content: [{ type: 'output_text', text: 'Recovered' }] }],
      usage: { input_tokens: 2, output_tokens: 1, total_tokens: 3 },
    },
  }) + '\n\n');
}).listen(process.env.PORT);
