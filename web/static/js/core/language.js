// Texts for people are written as "Indonesian / English". This is the one in the language of the page.
export function inLanguage(text, language = document.documentElement.dataset.uiLanguage) {
    const parts = text.split(' / ');
    return language === 'en' ? parts[parts.length - 1] : parts[0];
}
