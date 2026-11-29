// Runs only in a disposable npm project. Inventory arrives from Codefly's
// branch-checked checkout resolver. Package names come from their manifests.
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import path from "node:path";

const project = fs.realpathSync(process.cwd());
const manifest = (dir) =>
	JSON.parse(fs.readFileSync(path.join(dir, "package.json"), "utf8"));
const save = (file, data) =>
	fs.writeFileSync(file, JSON.stringify(data, null, 2) + "\n");
const fields = [
	"dependencies",
	"optionalDependencies",
	"devDependencies",
	"peerDependencies",
];
// Codefly's public kit namespaces plus the owners and npm scopes of the
// selected checkouts. A consumer cannot fall back to a published sibling
// just because the person has not added its producing checkout.
const scopes = new Set(["@codefly", "@codefly-dev"]);
const firstParty = (name) =>
	name === "codefly" ||
	(name.startsWith("@") && scopes.has(name.split("/")[0]));
const inside = (dir, file) => file === dir || file.startsWith(dir + path.sep);
function gitFiles(dir, patterns = []) {
	return execFileSync(
		"git",
		[
			"-C",
			dir,
			"ls-files",
			"-zc",
			"--others",
			"--exclude-standard",
			"--",
			...patterns,
		],
		{ maxBuffer: 64 << 20 },
	)
		.toString()
		.split("\0")
		.filter(Boolean);
}

const { checkouts, packagesDir: externalPackages } = JSON.parse(fs.readFileSync(0, "utf8"));
const providers = new Map();
const owners = new Map();
const roots = new Map();
for (const entry of checkouts) {
	const checkout = fs.realpathSync(entry.path);
	if (entry.repository) scopes.add("@" + entry.repository.split("/")[0]);
	if (
		inside(checkout, project) &&
		execFileSync("git", [
			"-C",
			checkout,
			"ls-files",
			"--",
			path.relative(checkout, path.join(project, "package.json")),
		]).length
	)
		throw new Error(
			"local npm install requires a generated projection, outside tracked project files",
		);
	for (const file of gitFiles(checkout, [
		"package.json",
		":(glob)**/package.json",
	])) {
		const dir = path.dirname(path.join(checkout, file));
		if (!fs.existsSync(path.join(dir, "package.json"))) continue; // deleted tracked file
		const { name } = manifest(dir);
		if (!name) continue;
		if (name.startsWith("@")) scopes.add(name.split("/")[0]);
		const dirs = providers.get(name) ?? new Set();
		dirs.add(dir);
		roots.set(dir, checkout);
		owners.set(dir, {
			repository: entry.repository,
			branch: entry.branch,
			commit: entry.commit,
			source: path.relative(checkout, dir) || ".",
		});
		providers.set(name, dirs);
	}
}

const root = manifest(project);
const existing = new Map();
const patterns = root.workspaces?.packages ?? root.workspaces ?? [];
for (const relative of fs.globSync(patterns, {
	cwd: project,
	exclude: ["**/node_modules/**"],
})) {
	const dir = path.join(project, relative);
	if (fs.existsSync(path.join(dir, "package.json")))
		existing.set(manifest(dir).name, dir);
}
const staging = path.join(project, ".codefly-local-npm");
if (fs.existsSync(staging) && fs.realpathSync(staging) !== staging)
	throw new Error("invalid local npm staging directory");
// Direct Next.js runs keep external dependencies outside the application.
// Projections stay self-contained for archiving or transfer to a builder.
const packagesDir = externalPackages ? fs.realpathSync(externalPackages) : staging;
const selected = new Map(),
	order = [],
	visiting = new Set();
function select(name) {
	if (visiting.has(name))
		throw new Error(
			"cyclic local npm build dependency: " + [...visiting, name].join(" -> "),
		);
	if (selected.has(name)) return selected.get(name);
	// Some generated bindings are themselves npm-shaped underneath the library
	// that publishes them. Only that outer library owns this name.
	const dirs = [...(providers.get(name) ?? [])];
	const candidates = dirs.filter(
		(dir) => !dirs.some((parent) => parent !== dir && inside(parent, dir)),
	);
	if (candidates.length !== 1)
		throw new Error(
			"expected one local source for " +
				name +
				", found " +
				candidates.length +
				": " +
				candidates.join(", "),
		);
	const source = candidates[0];
	const id = createHash("sha256").update(name).digest("hex").slice(0, 20);
	const target = existing.get(name) ?? path.join(packagesDir, id);
	if (
		(!inside(project, target) && !inside(packagesDir, target)) ||
		target === project || target === packagesDir
	)
		throw new Error("invalid package target: " + target);
	const data = manifest(source);
	if (!data.version) throw new Error("missing npm package version: " + source);
	const pkg = {
		name,
		version: data.version,
		...owners.get(source),
		dir: path.relative(project, target),
	};
	selected.set(name, pkg);
	visiting.add(name);
	if (fs.existsSync(target)) {
		if (fs.realpathSync(target) !== target || inside(source, target))
			throw new Error("unsafe local npm stage: " + target);
		fs.rmSync(target, { recursive: true });
	}
	fs.mkdirSync(target, { recursive: true });
	const digest = createHash("sha256");
	for (const file of gitFiles(source).sort()) {
		if (
			file
				.split("/")
				.some(
					(part) =>
						part === "node_modules" ||
						part === ".git" ||
						/^\.env($|\.)/.test(part),
				)
		)
			continue;
		const from = path.join(source, file);
		if (!fs.existsSync(from)) continue;
		if (fs.realpathSync(from) !== from || !fs.lstatSync(from).isFile())
			throw new Error("unsupported package source entry: " + from);
		const to = path.join(target, file);
		fs.mkdirSync(path.dirname(to), { recursive: true });
		fs.copyFileSync(from, to);
		const content = fs.readFileSync(to);
		digest
			.update(file)
			.update("\0")
			.update(fs.statSync(to).mode.toString(8))
			.update("\0")
			.update(createHash("sha256").update(content).digest());
	}
	// Packages may extend a tsconfig in an owning workspace above their
	// directory. Preserve those tracked compiler inputs at their original
	// repository-relative locations in the isolated build.
	const checkout = roots.get(source);
	const configRoot = path.join(staging, "configs", id);
	for (
		let dir = path.dirname(source);
		inside(checkout, dir);
		dir = path.dirname(dir)
	) {
		for (const file of fs
			.readdirSync(dir)
			.filter((name) => /^tsconfig(?:\..+)?\.json$/.test(name))) {
			const from = path.join(dir, file);
			if (fs.realpathSync(from) !== from || !fs.statSync(from).isFile())
				throw new Error("invalid owner compiler configuration: " + from);
			const relative = path.relative(checkout, from);
			const to = path.join(configRoot, relative);
			fs.mkdirSync(path.dirname(to), { recursive: true });
			fs.copyFileSync(from, to);
			digest
				.update(relative)
				.update("\0")
				.update(createHash("sha256").update(fs.readFileSync(to)).digest());
			pkg.configs = path.relative(project, configRoot);
		}
	}
	pkg.sourceSHA256 = digest.digest("hex");
	rewrite(data);
	save(path.join(target, "package.json"), data);
	visiting.delete(name);
	order.push(pkg);
	return pkg;
}
function rewrite(data) {
	for (const field of fields) {
		for (const name of Object.keys(data[field] ?? {})) {
			const spec = data[field][name];
			if (
				spec.startsWith("npm:") &&
				firstParty(spec.slice(4).replace(/@[^@/]+$/, ""))
			)
				throw new Error(
					"local source selection requires the declared package name for " +
						spec,
				);
			if (firstParty(name) || providers.has(name))
				data[field][name] = select(name).version;
		}
	}
}
rewrite(root);
// A frontend can validate the selected installation in its own build, while
// its ordinary build continues to enforce its published dependency contract.
if (root.scripts?.["build:local-sources"])
	root.scripts.build = "npm run build:local-sources";
for (const name of existing.keys()) select(name);
root.workspaces = [...new Set([...patterns, ...order.map((pkg) => pkg.dir)])];
save(path.join(project, "package.json"), root);
fs.mkdirSync(staging, { recursive: true });
save(path.join(staging, "packages.json"), order);
save(path.join(staging, "scopes.json"), [...scopes].sort());
