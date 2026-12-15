import { strict as assert } from "node:assert";
import { test } from "node:test";
import { calculateRelevanceScore } from "../src/lib/conversationSearch.ts";

test("conversation search ignores case and accents in names and queries", () => {
  for (const [name, query] of [
    ["Élodie", "elodie"],
    ["elodie", "ÉLODIE"],
    ["ÉLODIE", "éLoDiE"],
    ["E\u0301lodie", "elodie"],
    ["François", "FRANCOIS"],
    ["Réunion d’équipe", "REUNION D’EQUIPE"],
  ]) {
    assert.deepEqual(calculateRelevanceScore(name, query), { score: 1000, tier: 5 });
  }
});

test("accent-insensitive matches retain their relevance tier and score", () => {
  for (const [name, query, tier] of [
    ["Élodie Dupont", "elo", 4],
    ["Projet Équipe", "equipe", 3],
    ["Préférences", "fere", 2],
  ] as const) {
    const result = calculateRelevanceScore(name, query);
    assert.equal(result.tier, tier);
    assert.deepEqual(result, calculateRelevanceScore(name, query.toUpperCase()));
    assert.deepEqual(result, calculateRelevanceScore(
      name.normalize("NFD").replace(/\p{M}/gu, ""), query
    ));
  }
});

test("conversation search rejects unrelated names and treats regex characters literally", () => {
  assert.deepEqual(calculateRelevanceScore("Élodie", "alice"), { score: 0, tier: 0 });
  assert.deepEqual(calculateRelevanceScore("Équipe [Ops]", "[ops]"), { score: 693, tier: 2 });
  assert.deepEqual(calculateRelevanceScore("Équipe Ops", "[ops]"), { score: 0, tier: 0 });
});
