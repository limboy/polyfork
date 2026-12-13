import type { Asset } from "./mygo";

const ZH_QUERY_ALIASES: Record<string, string> = {
  鸟: "bird",
  鸟类: "bird",
  猫头鹰: "owl",
  狗: "dog",
  猫: "cat",
  鱼: "fish",
  虫: "insect",
  昆虫: "insect",
  树: "tree",
  树木: "tree",
  花: "flower",
  花朵: "flower",
  植物: "plant",
  车: "car",
  汽车: "car",
  车辆: "vehicle",
  载具: "vehicle",
  船: "boat",
  飞机: "plane",
  房子: "house",
  房屋: "house",
  建筑: "building",
  家具: "furniture",
  椅子: "chair",
  桌子: "table",
  武器: "weapon",
  动物: "animal",
  食物: "food",
  水果: "fruit",
  角色: "character",
  人物: "character",
  灯: "lamp",
  石头: "rock",
};

export function normalizeQuery(raw: string): string {
  return raw.trim().toLowerCase();
}

export function remoteQueryFor(raw: string): string {
  const q = normalizeQuery(raw);
  if (!q) return "";
  const alias = ZH_QUERY_ALIASES[q];
  if (alias) return alias;
  return /[a-z0-9]/i.test(q) ? raw.trim() : "";
}

export function matchesLocal(item: Asset, rawQuery: string): boolean {
  const q = normalizeQuery(rawQuery);
  if (!q) return true;

  const title = item.title.toLowerCase();
  const id = item.id.toLowerCase();

  for (const token of q.split(/\s+/)) {
    if (title.includes(token) || id.includes(token)) continue;
    const alias = ZH_QUERY_ALIASES[token];
    if (alias && (title.includes(alias) || id.includes(alias))) continue;
    return false;
  }
  return true;
}

export function filterItems(
  items: Asset[],
  opts: { query: string; kit: string; cls: string; remoteIds?: ReadonlySet<string> | null },
): Asset[] {
  const q = normalizeQuery(opts.query);
  return items.filter(
    (i) =>
      (!opts.kit || i.kit === opts.kit) &&
      (!opts.cls || i.class === opts.cls) &&
      (!q || matchesLocal(i, q) || !!opts.remoteIds?.has(i.id)),
  );
}
