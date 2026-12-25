import type { MetadataRoute } from "next";
import { SITE_URL } from "@/lib/site";

export const dynamic = "force-static";

// No trailing slashes: "/dashboard/" would leave "/dashboard" itself open.
const PRIVATE_PATHS = [
  "/dashboard",
  "/api",
  "/dl",
  "/settings",
  "/analytics",
  "/admin",
  "/spaces",
  "/tools",
  "/trash",
  "/share",
  "/_dev",
];

export default function robots(): MetadataRoute.Robots {
  return {
    rules: ["*", "Googlebot"].map((userAgent) => ({
      userAgent,
      allow: "/",
      disallow: PRIVATE_PATHS,
    })),
    sitemap: `${SITE_URL}/sitemap.xml`,
  };
}
