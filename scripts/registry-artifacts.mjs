import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import path from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';

class ArchiveNotReadyError extends Error {}

// Only an absent catalog/version is unpublished. Advertised archives must match.
export async function missingArtifacts(registry, release, directory, request = fetch) {
  assert.equal(registry, 'npm', 'unknown registry');
  if (release.npmPackages) {
    const missing = [];
    for (const { name, file } of release.npmPackages) {
      missing.push(...await missingArtifacts(registry, { version: release.version, npm: file, npmName: name }, directory, request));
    }
    return missing;
  }
  const url = `https://registry.npmjs.org/${encodeURIComponent(release.npmName ?? '@aexhq/brain').replaceAll('%40', '@')}`;
  const response = await request(url, { headers: { Accept: 'application/vnd.npm.install-v1+json' }, signal: AbortSignal.timeout(30000) });
  const files = [release.npm];
  if (response.status === 404) return files;
  assert.equal(response.status, 200, `${registry} metadata: HTTP ${response.status}`);
  const metadata = await response.json();
  // npm install reads this catalog, which can lag the per-version endpoint.
  if (!metadata.versions?.[release.version]) return files;
  const published = [{ filename: release.npm, url: metadata.versions[release.version].dist.tarball }];
  const missing = [];
  for (const file of files) {
    const remote = published.find(item => item.filename === file);
    if (!remote) { missing.push(file); continue; }
    const download = await request(remote.url, { signal: AbortSignal.timeout(30000) });
    if (download.status === 404) {
      await download.body?.cancel();
      throw new ArchiveNotReadyError(`${file}: HTTP 404; advertised archive is not available yet`);
    }
    assert.equal(download.status, 200, `${file}: HTTP ${download.status}`);
    assert.ok((await readFile(path.join(directory, file))).equals(Buffer.from(await download.arrayBuffer())),
      `${file} already exists with different bytes; bump the SDK version or the server package version`);
  }
  return missing;
}

// Registries acknowledge uploads before metadata and archives become visible. Poll
// only reads; never repeat a publish. Outages and byte mismatches still fail fast.
export async function waitForArtifacts(registry, release, directory, { request = fetch, pause = delay, attempts = 20 } = {}) {
  for (let attempt = 0; attempt < attempts; attempt++) {
    try {
      if ((await missingArtifacts(registry, release, directory, request)).length === 0) return;
    } catch (error) {
      if (!(error instanceof ArchiveNotReadyError)) throw error;
    }
    if (attempt + 1 < attempts) await pause(15000);
  }
  throw new Error(`${registry} did not expose the tested distributions before the verification deadline`);
}
