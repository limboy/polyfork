import { expect, test } from "bun:test";
import type { Asset } from "./mygo";
import { filterItems, matchesLocal, normalizeQuery, remoteQueryFor } from "./search";

const asset = (id: string, title: string, extra: Partial<Asset> = {}): Asset => ({
  id,
  title,
  glb: `${id}.glb`,
  ...extra,
});

const catalog = [
  asset("owl-base", "Owl", { class: "animal" }),
  asset("snowy-owl-9e83d6", "Snowy Owl", { class: "animal", kit: "christmas-village-fbc27a", kit_title: "Christmas Village" }),
  asset("hiker-3d1a41", "Hiker", { class: "character", kit: "nature-forest-kit-f29d6a", kit_title: "Nature & Forest Kit" }),
  asset("forest-ranger-6906b0", "Forest Ranger", { class: "character", kit: "nature-forest-kit-f29d6a", kit_title: "Nature & Forest Kit" }),
  asset("pine-tree-444444", "Pine Tree", { class: "prop", kit: "nature-forest-kit-f29d6a", kit_title: "Nature & Forest Kit" }),
  asset("seven-spot-ladybird-base", "Seven spot ladybird", { class: "animal" }),
];

test("normalizeQuery and remoteQueryFor handle whitespace, aliases and non-ASCII queries", () => {
  expect(normalizeQuery("  Bird  ")).toBe("bird");
  expect(remoteQueryFor("  Bird  ")).toBe("Bird");
  expect(remoteQueryFor("猫头鹰")).toBe("owl");
  expect(remoteQueryFor("鸟")).toBe("bird");
  expect(remoteQueryFor("不存在的中文词")).toBe("");
  expect(remoteQueryFor("   ")).toBe("");
});

test("matchesLocal restricts local matches to title and id", () => {
  expect(matchesLocal(catalog[0]!, "owl")).toBe(true);
  expect(matchesLocal(catalog[0]!, "猫头鹰")).toBe(true);
  expect(matchesLocal(catalog[5]!, "bir")).toBe(true);
  expect(matchesLocal(catalog[1]!, "snowy owl")).toBe(true);
  expect(matchesLocal(catalog[0]!, "snowy owl")).toBe(false);
  // Does not match class or kit_title/kit
  expect(matchesLocal(catalog[0]!, "animal")).toBe(false);
  expect(matchesLocal(catalog[2]!, "nature")).toBe(false);
});

test("regression: Hiker and Forest Ranger do not match 'tree', and Hiker does not match 'forest'", () => {
  expect(matchesLocal(catalog[2]!, "tree")).toBe(false);
  expect(matchesLocal(catalog[3]!, "tree")).toBe(false);
  expect(matchesLocal(catalog[4]!, "tree")).toBe(true);
  expect(matchesLocal(catalog[2]!, "forest")).toBe(false);
  expect(matchesLocal(catalog[3]!, "forest")).toBe(true);
});

test("filterItems merges remoteIds while preserving kit and class filters", () => {
  const remoteIds = new Set(["owl-base", "snowy-owl-9e83d6"]);
  expect(filterItems(catalog, { query: "bird", kit: "", cls: "", remoteIds }).map((i) => i.id)).toEqual([
    "owl-base",
    "snowy-owl-9e83d6",
    "seven-spot-ladybird-base",
  ]);
  expect(filterItems(catalog, { query: "bird", kit: "", cls: "animal", remoteIds }).map((i) => i.id)).toEqual([
    "owl-base",
    "snowy-owl-9e83d6",
    "seven-spot-ladybird-base",
  ]);
  expect(filterItems(catalog, { query: "bird", kit: "christmas-village-fbc27a", cls: "", remoteIds }).map((i) => i.id)).toEqual([
    "snowy-owl-9e83d6",
  ]);
});
