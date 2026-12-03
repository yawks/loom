import { unified } from "unified";
import remarkParse from "remark-parse";
import type { Root, RootContent } from "mdast";

const parser = unified().use(remarkParse);
const urlPattern = /https?:\/\/[^\s<>"'\]\u200b]+/g;

function trimUrl(value: string): string {
  let url = value.replace(/[.,;!?]+$/, "");
  while (url.endsWith(")") && url.split(")").length > url.split("(").length) {
    url = url.slice(0, -1);
  }
  return url;
}

/** Find a link worth previewing, excluding media already rendered by Markdown. */
export function extractFirstUrl(text: string): string | null {
  const tree = parser.parse(text) as Root;
  const definitions = new Map<string, string>();
  const imageUrls = new Set<string>();
  const candidates: string[] = [];
  const visit = (node: Root | RootContent, callback: (node: RootContent) => void) => {
    if (node.type !== "root") callback(node);
    if ("children" in node) {
      for (const child of node.children) visit(child, callback);
    }
  };
  visit(tree, (node) => {
    if (node.type === "definition") definitions.set(node.identifier, node.url);
  });
  visit(tree, (node) => {
    if (node.type === "image") imageUrls.add(node.url);
    if (node.type === "imageReference") {
      const url = definitions.get(node.identifier);
      if (url) imageUrls.add(url);
    }
  });
  const collect = (node: Root | RootContent) => {
    switch (node.type) {
      case "image":
      case "imageReference":
      case "definition":
      case "code":
      case "inlineCode":
        return;
      case "link":
        candidates.push(node.url);
        return;
      case "linkReference": {
        const url = definitions.get(node.identifier);
        if (url) candidates.push(url);
        return;
      }
      case "text":
      case "html":
        for (const match of node.value.matchAll(urlPattern)) {
          candidates.push(trimUrl(match[0]));
        }
        return;
    }
    if ("children" in node) node.children.forEach(collect);
  };
  collect(tree);
  return candidates.find((url) => /^https?:\/\//i.test(url) && !imageUrls.has(url)) ?? null;
}
