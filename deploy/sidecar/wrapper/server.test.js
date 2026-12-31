// Guards the dependency overrides in package.json: the versions they are there
// to provide, and that the library still works on top of them. No network
// beyond loopback. Run by the Dockerfile's build stage, or `npm test`.

'use strict';

const assert = require('node:assert/strict');
const { spawn } = require('node:child_process');
const { once } = require('node:events');
const fs = require('node:fs');
const http = require('node:http');
const path = require('node:path');
const test = require('node:test');

const MODULES = path.join(__dirname, 'node_modules');

const PAGE = `<!doctype html><html><head>
<meta property="og:title" content=" Tea &amp; Kettle ">
<meta property="og:price:amount" content="39.99">
<meta property="og:price:currency" content="USD">
<meta property="og:image" content="https://shop.example/kettle.jpg">
</head><body><p>unclosed<p>markup</body></html>`;

function installedVersions(name) {
	return fs
		.readdirSync(MODULES, { recursive: true })
		.filter((p) => p === path.join(name, 'package.json')
			|| p.endsWith(path.join('node_modules', name, 'package.json')))
		.map((p) => JSON.parse(fs.readFileSync(path.join(MODULES, p), 'utf8')).version);
}

function atLeast(version, floor) {
	return version.localeCompare(floor, 'en', { numeric: true }) >= 0;
}

for (const [name, floor] of [['cross-spawn', '7.1.1'], ['parse5', '8.1.1']]) {
	test(`every installed ${name} is at least ${floor}`, () => {
		const versions = installedVersions(name);
		assert.notEqual(versions.length, 0);
		for (const v of versions) assert.ok(atLeast(v, floor), `${name} ${v}`);
	});
}

test('child-process-promise runs a command through cross-spawn', async () => {
	// eslint-disable-next-line global-require
	const cpp = require('child-process-promise');
	const arg = 'a b&<c>';
	const { stdout } = await cpp.spawn(
		process.execPath,
		['-e', 'process.stdout.write(process.argv[1])', arg],
		{ capture: ['stdout'] },
	);
	assert.equal(stdout, arg);
});

test('/extract returns the product on a page', { timeout: 30000 }, async (t) => {
	const shop = http.createServer((req, res) => {
		res.setHeader('content-type', 'text/html; charset=utf-8');
		res.end(PAGE);
	});
	shop.listen(0, '127.0.0.1');
	await once(shop, 'listening');
	t.after(() => shop.close());

	// server.js logs the port it was given rather than the one it got, so pick
	// a free one first.
	const probe = http.createServer().listen(0, '127.0.0.1');
	await once(probe, 'listening');
	const { port } = probe.address();
	probe.close();
	await once(probe, 'close');

	const child = spawn(process.execPath, [path.join(__dirname, 'server.js')], {
		env: { ...process.env, HOST: '127.0.0.1', PORT: String(port) },
		stdio: ['ignore', 'pipe', 'inherit'],
	});
	t.after(() => child.kill());
	await Promise.race([
		once(child.stdout, 'data'),
		once(child, 'exit').then(() => assert.fail('server.js exited')),
	]);

	const base = `http://127.0.0.1:${port}`;
	const health = await (await fetch(`${base}/healthz`)).json();
	assert.deepEqual(health, { ok: true, library: true });

	const target = encodeURIComponent(`http://127.0.0.1:${shop.address().port}/item`);
	const got = await (await fetch(`${base}/extract?url=${target}`)).json();
	assert.equal(got.error, undefined);
	assert.equal(got.title, 'Tea & Kettle');
	assert.equal(got.price, '39.99 USD');
	assert.deepEqual(got.images, ['https://shop.example/kettle.jpg']);
});
