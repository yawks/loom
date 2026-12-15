const normalizeSearchText = (text: string): string =>
  text.toLowerCase().normalize("NFD").replace(/\p{M}/gu, "");

export function calculateRelevanceScore(name: string, query: string): { score: number; tier: number } {
  const normalizedName = normalizeSearchText(name);
  const normalizedQuery = normalizeSearchText(query);

  if (normalizedName === normalizedQuery) {
    return { score: 1000, tier: 5 };
  }

  if (normalizedName.startsWith(normalizedQuery)) {
    return { score: 900 - (normalizedName.length - normalizedQuery.length), tier: 4 };
  }

  const wordBoundaryRegex = new RegExp(`\\b${normalizedQuery.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`, 'i');
  if (wordBoundaryRegex.test(normalizedName)) {
    return { score: 800 - normalizedName.indexOf(normalizedQuery), tier: 3 };
  }

  if (normalizedName.includes(normalizedQuery)) {
    return { score: 700 - normalizedName.indexOf(normalizedQuery), tier: 2 };
  }

  return { score: 0, tier: 0 };
}
