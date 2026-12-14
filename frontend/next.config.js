/** @type {import('next').NextConfig} */

const nextConfig = {
  turbopack: {
  },
  agentRules: false,
  experimental: {
    agentUpgrade: false,
  },
}

module.exports = process.env.ANALYZE === 'true'
  ? require('@next/bundle-analyzer')({ enabled: true })(nextConfig)
  : nextConfig

  