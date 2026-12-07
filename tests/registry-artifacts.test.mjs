import assert from 'node:assert/strict';
import test from 'node:test';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { missingArtifacts, waitForArtifacts } from '../scripts/registry-artifacts.mjs';
import { validateRelease } from '../scripts/validate-sdk-release.mjs';

test('release admission rejects PR runs, another source, and failed verification or deployment', () => {
  const commit = 'a'.repeat(40), repository = 'aexhq/brain', ref = `refs/tags/release/sha-${commit}`;
  const run = { repository: { full_name: repository }, head_sha: commit, head_branch: 'main', event: 'push', path: '.github/workflows/ci.yml' };
  const jobs = ['build-test', 'publish', 'deploy-docs'].map(name => ({ name, conclusion: 'success' }));
  validateRelease(run, jobs, repository, commit, ref);
  assert.throws(() => validateRelease({ ...run, event: 'pull_request' }, jobs, repository, commit, ref));
  assert.throws(() => validateRelease({ ...run, head_sha: 'b'.repeat(40) }, jobs, repository, commit, ref));
  assert.throws(() => validateRelease(run, jobs, repository, commit, 'refs/heads/main'));
  for (const job of jobs) {
    assert.throws(() => validateRelease(run, jobs.map(item => item === job ? { ...item, conclusion: 'failure' } : item), repository, commit, ref));
  }
});

test('publication distinguishes missing versions, immutable matches, outages and version reuse', async t => {
  const directory = await mkdtemp(path.join(tmpdir(), 'brain-registry-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const release = { version: '1.0.0', npm: 'sdk.tgz' };
  await writeFile(path.join(directory, release.npm), 'tested bytes');
  const registry = 'npm';
  const expected = [release.npm];
  assert.deepEqual(await missingArtifacts(registry, release, directory, async () => new Response('', { status: 404 })), expected);
  await assert.rejects(missingArtifacts(registry, release, directory, async () => new Response('', { status: 503 })), /HTTP 503/);
  const metadata = { versions: { '1.0.0': { dist: { tarball: 'https://files.test/sdk' } } } };
  const immutableRequest = bytes => async url => url.startsWith('https://files.test/') ? new Response(bytes) : Response.json(metadata);
  assert.deepEqual(await missingArtifacts(registry, release, directory, immutableRequest('tested bytes')), []);
  await assert.rejects(missingArtifacts(registry, release, directory, immutableRequest('different bytes')), /bump the SDK version/);

  let reads = 0, waits = 0;
  const pause = async () => { waits++; };
  const request = async url => {
    if (url.startsWith('https://files.test/')) return new Response('tested bytes');
    if (++reads < 3) return new Response('', { status: 404 });
    return Response.json({ versions: { '1.0.0': { dist: { tarball: 'https://files.test/sdk' } } } });
  };
  await waitForArtifacts('npm', release, directory, { request, pause, attempts: 3 });
  assert.equal(reads, 3);
  assert.equal(waits, 2);
  await assert.rejects(waitForArtifacts('npm', release, directory, { request: async () => new Response('', { status: 404 }), pause, attempts: 2 }), /verification deadline/);
  await assert.rejects(waitForArtifacts('npm', release, directory, { request: async () => new Response('', { status: 503 }), pause, attempts: 2 }), /HTTP 503/);
});

test('server publication checks every platform before publishing the main package', async t => {
  const directory = await mkdtemp(path.join(tmpdir(), 'brain-registry-server-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const release = { version: '2.1.0', npmPackages: [
    { name: '@aexhq/brainserver-linux-x64', file: 'linux.tgz' },
    { name: 'brainserver', file: 'server.tgz' },
  ] };
  for (const p of release.npmPackages) await writeFile(path.join(directory, p.file), 'tested bytes');
  const seen = [];
  const request = async url => {
    seen.push(url);
    if (url.includes('@aexhq')) return Response.json({ versions: { '2.1.0': { dist: { tarball: 'https://files.test/linux.tgz' } } } });
    if (url.startsWith('https://files.test/')) return new Response('tested bytes');
    return new Response('', { status: 404 });
  };
  assert.deepEqual(await missingArtifacts('npm', release, directory, request), ['server.tgz']);
  assert.deepEqual(seen, ['https://registry.npmjs.org/@aexhq%2Fbrainserver-linux-x64', 'https://files.test/linux.tgz', 'https://registry.npmjs.org/brainserver']);
});

test('publication waits until the npm install catalog exposes the version', async () => {
  let reads = 0;
  const missing = await missingArtifacts('npm', { version: '2.3.0', npm: 'sdk.tgz' }, '.', async (url, options) => {
    reads++;
    assert.equal(url, 'https://registry.npmjs.org/@aexhq%2Fbrain');
    assert.equal(options.headers.Accept, 'application/vnd.npm.install-v1+json');
    return Response.json({ versions: {} });
  });
  assert.deepEqual(missing, ['sdk.tgz']);
  assert.equal(reads, 1, 'do not download an archive before npm can install it');
});

test('readiness waits for an advertised archive without treating it as unpublished', async t => {
  const directory = await mkdtemp(path.join(tmpdir(), 'brain-registry-archive-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const release = { version: '1.0.0', npm: 'sdk.tgz' };
  await writeFile(path.join(directory, release.npm), 'tested bytes');
  const archive = 'https://files.test/sdk';
  const metadata = { versions: { '1.0.0': { dist: { tarball: archive } } } };
  let downloads = 0, waits = 0, cancelled = 0;
  const request = async url => {
    if (url !== archive) return Response.json(metadata);
    return ++downloads < 3
      ? new Response(new ReadableStream({ cancel() { cancelled++; } }), { status: 404 })
      : new Response('tested bytes');
  };
  await assert.rejects(missingArtifacts('npm', release, directory, request), /HTTP 404/);
  downloads = 0;
  await waitForArtifacts('npm', release, directory, { request, pause: async () => { waits++; }, attempts: 3 });
  assert.equal(downloads, 3);
  assert.equal(waits, 2);
  assert.equal(cancelled, 3, 'release unavailable bodies before failing preflight or polling again');
});

test('readiness bounds polling when an advertised archive stays unavailable', async t => {
  const directory = await mkdtemp(path.join(tmpdir(), 'brain-registry-deadline-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const release = { version: '1.0.0', npm: 'sdk.tgz' };
  const archive = 'https://files.test/sdk';
  let downloads = 0, waits = 0;
  const request = async url => {
    if (url !== archive) return Response.json({ versions: { '1.0.0': { dist: { tarball: archive } } } });
    downloads++;
    return new Response('', { status: 404 });
  };
  await assert.rejects(waitForArtifacts('npm', release, directory, {
    request, pause: async () => { waits++; }, attempts: 3,
  }), /verification deadline/);
  assert.equal(downloads, 3);
  assert.equal(waits, 2);
});

test('readiness preserves failures and byte checks after archive propagation', async t => {
  const directory = await mkdtemp(path.join(tmpdir(), 'brain-registry-errors-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const release = { version: '1.0.0', npm: 'sdk.tgz' };
  await writeFile(path.join(directory, release.npm), 'tested bytes');
  const archive = 'https://files.test/sdk';
  for (const [status, error] of [[401, /HTTP 401/], [403, /HTTP 403/], [429, /HTTP 429/],
    [503, /HTTP 503/], [200, /bump the SDK version/]]) {
    await t.test(`HTTP ${status}`, async () => {
      let downloads = 0, waits = 0;
      const request = async url => {
        if (url !== archive) return Response.json({ versions: { '1.0.0': { dist: { tarball: archive } } } });
        if (++downloads === 1) return new Response('', { status: 404 });
        return new Response('different bytes', { status });
      };
      await assert.rejects(waitForArtifacts('npm', release, directory, {
        request, pause: async () => { waits++; }, attempts: 4,
      }), error);
      assert.equal(downloads, 2);
      assert.equal(waits, 1);
    });
  }
});

test('server readiness verifies every archive after a platform becomes visible', async t => {
  const directory = await mkdtemp(path.join(tmpdir(), 'brain-registry-platform-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const release = { version: '1.0.0', npmPackages: [
    { name: '@aexhq/brainserver-linux-x64', file: 'linux.tgz' },
    { name: 'brainserver', file: 'server.tgz' },
  ] };
  for (const { file } of release.npmPackages) await writeFile(path.join(directory, file), file);
  let platformReads = 0, serverReads = 0, waits = 0;
  const request = async url => {
    if (url === 'https://files.test/linux.tgz') {
      platformReads++;
      return new Response('linux.tgz');
    }
    if (url === 'https://files.test/server.tgz') {
      serverReads++;
      return new Response('server.tgz');
    }
    const file = url.includes('@aexhq') ? 'linux.tgz' : 'server.tgz';
    return Response.json({ versions: { '1.0.0': { dist: { tarball: `https://files.test/${file}` } } } });
  };
  let pending = true;
  const propagatingRequest = async url => {
    if (pending && url === 'https://files.test/linux.tgz') {
      pending = false;
      return new Response('', { status: 404 });
    }
    return request(url);
  };
  await waitForArtifacts('npm', release, directory, {
    request: propagatingRequest, pause: async () => { waits++; }, attempts: 2,
  });
  assert.equal(platformReads, 1);
  assert.equal(serverReads, 1);
  assert.equal(waits, 1);
});
