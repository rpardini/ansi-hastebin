// Copies the npm-managed browser libraries into static/vendor/, where the Go
// binary embeds them. Run `npm ci && npm run vendor` after a version bump and
// commit the result; CI fails when the copy differs from package-lock.json.
import {copyFileSync, mkdirSync, readFileSync, rmSync, writeFileSync} from 'node:fs';

const libraries = [
    {name: 'zstddec', files: {'dist/zstddec-stream.mjs': 'zstddec-stream.mjs', LICENSE: 'LICENSE'}}
];

for (const {name, files} of libraries) {
    const source = `node_modules/${name}`;
    const target = `static/vendor/${name}`;
    const {version} = JSON.parse(readFileSync(`${source}/package.json`, 'utf8'));
    rmSync(target, {recursive: true, force: true});
    mkdirSync(target, {recursive: true});
    for (const [from, to] of Object.entries(files)) copyFileSync(`${source}/${from}`, `${target}/${to}`);
    writeFileSync(`${target}/VERSION`, `${name}@${version}\n`);
    console.log(`${name}@${version} -> ${target}`);
}
