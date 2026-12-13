// Complete catalogue for tooling and explicitly requested full loads.
// The runtime loads scopes lazily (see src/i18n/index.ts); this file exists so
// tests and tooling can flatten every namespace that ships with the locale.
import consoleMessages from './console'
import core from './core'
import admin from './admin'
import usageContent from './usageContent'

export default {
  ...core,
  ...consoleMessages,
  admin,
  usageContent,
}
