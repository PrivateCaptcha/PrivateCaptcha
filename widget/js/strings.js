'use strict';

export const CLICK_TO_VERIFY = 'click_to_verify';
const NOT_A_ROBOT = 'not_a_robot';
export const VERIFYING = 'verifying';
export const SUCCESS = 'success';
export const UNAVAILABLE = 'unavailable';
export const INCOMPLETE = 'incomplete';
export const ERROR = 'error';
export const TESTING = 'testing';
export const NOTICE = 'notice';

export const STRINGS = {
    // English
    'en': {
        [CLICK_TO_VERIFY]: 'Click to verify',
        [NOT_A_ROBOT]: 'I am not a robot',
        [VERIFYING]: 'Verifying',
        [SUCCESS]: 'Verified',
        [UNAVAILABLE]: 'Not available',
        [INCOMPLETE]: 'incomplete',
        [ERROR]: 'error',
        [TESTING]: 'testing',
        [NOTICE]: 'notice',
    },
    // German
    'de': {
        [CLICK_TO_VERIFY]: 'Zum Bestätigen klicken',
        [NOT_A_ROBOT]: 'Ich bin kein Roboter',
        [VERIFYING]: 'Wird überprüft',
        [SUCCESS]: 'Verifiziert',
        [UNAVAILABLE]: 'Nicht verfügbar',
        [INCOMPLETE]: 'unvollständig',
        [ERROR]: 'fehler',
        [TESTING]: 'testmodus',
        [NOTICE]: 'hinweis',
    },
    // Spanish
    'es': {
        [CLICK_TO_VERIFY]: 'Haz clic para verificar',
        [NOT_A_ROBOT]: 'No soy un robot',
        [VERIFYING]: 'Verificando',
        [SUCCESS]: 'Verificado',
        [UNAVAILABLE]: 'No disponible',
        [INCOMPLETE]: 'incompleto',
        [ERROR]: 'error',
        [TESTING]: 'prueba',
        [NOTICE]: 'aviso',
    },
    // French
    'fr': {
        [CLICK_TO_VERIFY]: 'Cliquez pour vérifier',
        [NOT_A_ROBOT]: 'Je ne suis pas un robot',
        [VERIFYING]: 'Vérification en cours',
        [SUCCESS]: 'Vérifié',
        [UNAVAILABLE]: 'Non disponible',
        [INCOMPLETE]: 'incomplet',
        [ERROR]: 'erreur',
        [TESTING]: 'test',
        [NOTICE]: 'avis',
    },
    // Italian
    'it': {
        [CLICK_TO_VERIFY]: 'Clicca per verificare',
        [NOT_A_ROBOT]: 'Non sono un robot',
        [VERIFYING]: 'Verifica in corso',
        [SUCCESS]: 'Verificato',
        [UNAVAILABLE]: 'Non disponibile',
        [INCOMPLETE]: 'incompleto',
        [ERROR]: 'errore',
        [TESTING]: 'test',
        [NOTICE]: 'avviso',
    },
    // Dutch
    'nl': {
        [CLICK_TO_VERIFY]: 'Klik om te verifiëren',
        [NOT_A_ROBOT]: 'Ik ben geen robot',
        [VERIFYING]: 'Bezig met verifiëren',
        [SUCCESS]: 'Geverifieerd',
        [UNAVAILABLE]: 'Niet beschikbaar',
        [INCOMPLETE]: 'onvolledig',
        [ERROR]: 'fout',
        [TESTING]: 'testen',
        [NOTICE]: 'melding',
    },
    // Swedish
    'sv': {
        [CLICK_TO_VERIFY]: 'Klicka för att verifiera',
        [NOT_A_ROBOT]: 'Jag är inte en robot',
        [VERIFYING]: 'Verifierar',
        [SUCCESS]: 'Verifierad',
        [UNAVAILABLE]: 'Inte tillgänglig',
        [INCOMPLETE]: 'ofullständig',
        [ERROR]: 'fel',
        [TESTING]: 'test',
        [NOTICE]: 'notis',
    },
    // Norwegian (Bokmal)
    'no': {
        [CLICK_TO_VERIFY]: 'Klikk for å bekrefte',
        [NOT_A_ROBOT]: 'Jeg er ikke en robot',
        [VERIFYING]: 'Bekrefter',
        [SUCCESS]: 'Bekreftet',
        [UNAVAILABLE]: 'Ikke tilgjengelig',
        [INCOMPLETE]: 'ufullstendig',
        [ERROR]: 'feil',
        [TESTING]: 'test',
        [NOTICE]: 'varsel',
    },
    // Polish
    'pl': {
        [CLICK_TO_VERIFY]: 'Kliknij, aby zweryfikować',
        [NOT_A_ROBOT]: 'Nie jestem robotem',
        [VERIFYING]: 'Weryfikowanie',
        [SUCCESS]: 'Zweryfikowano',
        [UNAVAILABLE]: 'Niedostępne',
        [INCOMPLETE]: 'niekompletne',
        [ERROR]: 'błąd',
        [TESTING]: 'test',
        [NOTICE]: 'uwaga',
    },
    // Ukrainian
    'uk': {
        [CLICK_TO_VERIFY]: 'Натисніть для перевірки',
        [NOT_A_ROBOT]: 'Я не робот',
        [VERIFYING]: 'Виконується перевірка',
        [SUCCESS]: 'Підтверджено',
        [UNAVAILABLE]: 'Недоступно',
        [INCOMPLETE]: 'неповний',
        [ERROR]: 'помилка',
        [TESTING]: 'тестування',
        [NOTICE]: 'увага',
    },
    // Turkish
    'tr': {
        [CLICK_TO_VERIFY]: 'Doğrulamak için tıklayın',
        [NOT_A_ROBOT]: 'Ben robot değilim',
        [VERIFYING]: 'Doğrulanıyor',
        [SUCCESS]: 'Doğrulandı',
        [UNAVAILABLE]: 'Kullanılamıyor',
        [INCOMPLETE]: 'eksik',
        [ERROR]: 'hata',
        [TESTING]: 'test',
        [NOTICE]: 'bildirim',
    },
    // Finnish
    'fi': {
        [CLICK_TO_VERIFY]: 'Napsauta vahvistaaksesi',
        [NOT_A_ROBOT]: 'En ole robotti',
        [VERIFYING]: 'Vahvistetaan',
        [SUCCESS]: 'Vahvistettu',
        [UNAVAILABLE]: 'Ei saatavilla',
        [INCOMPLETE]: 'epätäydellinen',
        [ERROR]: 'virhe',
        [TESTING]: 'testi',
        [NOTICE]: 'ilmoitus',
    },
    // Estonian
    'et': {
        [CLICK_TO_VERIFY]: 'Klõpsa kinnitamiseks',
        [NOT_A_ROBOT]: 'Ma ei ole robot',
        [VERIFYING]: 'Kinnitamine',
        [SUCCESS]: 'Kinnitatud',
        [UNAVAILABLE]: 'Pole saadaval',
        [INCOMPLETE]: 'puudulik',
        [ERROR]: 'viga',
        [TESTING]: 'test',
        [NOTICE]: 'teade',
    },
    // Hungarian
    'hu': {
        [CLICK_TO_VERIFY]: 'Kattintson az ellenőrzéshez',
        [NOT_A_ROBOT]: 'Nem vagyok robot',
        [VERIFYING]: 'Ellenőrzés folyamatban',
        [SUCCESS]: 'Ellenőrizve',
        [UNAVAILABLE]: 'Nem érhető el',
        [INCOMPLETE]: 'hiányos',
        [ERROR]: 'hiba',
        [TESTING]: 'tesztelés',
        [NOTICE]: 'értesítés',
    },
    // Bulgarian
    'bg': {
        [CLICK_TO_VERIFY]: 'Кликнете, за да потвърдите',
        [NOT_A_ROBOT]: 'Не съм робот',
        [VERIFYING]: 'Извършва се проверка',
        [SUCCESS]: 'Потвърдено',
        [UNAVAILABLE]: 'Недостъпно',
        [INCOMPLETE]: 'незавършено',
        [ERROR]: 'грешка',
        [TESTING]: 'тестване',
        [NOTICE]: 'известие',
    },
    // Czech
    'cs': {
        [CLICK_TO_VERIFY]: 'Kliknutím ověřte',
        [NOT_A_ROBOT]: 'Nejsem robot',
        [VERIFYING]: 'Probíhá ověřování',
        [SUCCESS]: 'Ověřeno',
        [UNAVAILABLE]: 'Není k dispozici',
        [INCOMPLETE]: 'neúplné',
        [ERROR]: 'chyba',
        [TESTING]: 'testování',
        [NOTICE]: 'upozornění',
    },
    // Danish
    'da': {
        [CLICK_TO_VERIFY]: 'Klik for at bekræfte',
        [NOT_A_ROBOT]: 'Jeg er ikke en robot',
        [VERIFYING]: 'Bekræfter',
        [SUCCESS]: 'Bekræftet',
        [UNAVAILABLE]: 'Ikke tilgængelig',
        [INCOMPLETE]: 'ufuldstændig',
        [ERROR]: 'fejl',
        [TESTING]: 'test',
        [NOTICE]: 'meddelelse',
    },
    // Greek
    'el': {
        [CLICK_TO_VERIFY]: 'Κάντε κλικ για επαλήθευση',
        [NOT_A_ROBOT]: 'Δεν είμαι ρομπότ',
        [VERIFYING]: 'Επαλήθευση σε εξέλιξη',
        [SUCCESS]: 'Επαληθεύτηκε',
        [UNAVAILABLE]: 'Μη διαθέσιμο',
        [INCOMPLETE]: 'ημιτελές',
        [ERROR]: 'σφάλμα',
        [TESTING]: 'δοκιμή',
        [NOTICE]: 'ειδοποίηση',
    },
    // Irish
    'ga': {
        [CLICK_TO_VERIFY]: 'Cliceáil le fíorú',
        [NOT_A_ROBOT]: 'Ní róbat mé',
        [VERIFYING]: 'Á fhíorú',
        [SUCCESS]: 'Fíoraithe',
        [UNAVAILABLE]: 'Níl sé ar fáil',
        [INCOMPLETE]: 'neamhiomlán',
        [ERROR]: 'earráid',
        [TESTING]: 'tástáil',
        [NOTICE]: 'fógra',
    },
    // Croatian
    'hr': {
        [CLICK_TO_VERIFY]: 'Kliknite za provjeru',
        [NOT_A_ROBOT]: 'Nisam robot',
        [VERIFYING]: 'Provjera je u tijeku',
        [SUCCESS]: 'Potvrđeno',
        [UNAVAILABLE]: 'Nije dostupno',
        [INCOMPLETE]: 'nepotpuno',
        [ERROR]: 'pogreška',
        [TESTING]: 'testiranje',
        [NOTICE]: 'obavijest',
    },
    // Lithuanian
    'lt': {
        [CLICK_TO_VERIFY]: 'Spustelėkite, kad patvirtintumėte',
        [NOT_A_ROBOT]: 'Aš nesu robotas',
        [VERIFYING]: 'Tikrinama',
        [SUCCESS]: 'Patvirtinta',
        [UNAVAILABLE]: 'Nepasiekiama',
        [INCOMPLETE]: 'nebaigta',
        [ERROR]: 'klaida',
        [TESTING]: 'testavimas',
        [NOTICE]: 'pranešimas',
    },
    // Latvian
    'lv': {
        [CLICK_TO_VERIFY]: 'Noklikšķiniet, lai apstiprinātu',
        [NOT_A_ROBOT]: 'Es neesmu robots',
        [VERIFYING]: 'Notiek pārbaude',
        [SUCCESS]: 'Apstiprināts',
        [UNAVAILABLE]: 'Nav pieejams',
        [INCOMPLETE]: 'nepabeigts',
        [ERROR]: 'kļūda',
        [TESTING]: 'testēšana',
        [NOTICE]: 'paziņojums',
    },
    // Maltese
    'mt': {
        [CLICK_TO_VERIFY]: 'Ikklikkja biex tivverifika',
        [NOT_A_ROBOT]: "M'iniex robot",
        [VERIFYING]: 'Qed jiġi vverifikat',
        [SUCCESS]: 'Ivverifikat',
        [UNAVAILABLE]: 'Mhux disponibbli',
        [INCOMPLETE]: 'mhux komplut',
        [ERROR]: 'żball',
        [TESTING]: 'ittestjar',
        [NOTICE]: 'avviż',
    },
    // Portuguese
    'pt': {
        [CLICK_TO_VERIFY]: 'Clique para verificar',
        [NOT_A_ROBOT]: 'Não sou um robô',
        [VERIFYING]: 'A verificar',
        [SUCCESS]: 'Verificado',
        [UNAVAILABLE]: 'Indisponível',
        [INCOMPLETE]: 'incompleto',
        [ERROR]: 'erro',
        [TESTING]: 'teste',
        [NOTICE]: 'aviso',
    },
    // Romanian
    'ro': {
        [CLICK_TO_VERIFY]: 'Faceți clic pentru a verifica',
        [NOT_A_ROBOT]: 'Nu sunt un robot',
        [VERIFYING]: 'Se verifică',
        [SUCCESS]: 'Verificat',
        [UNAVAILABLE]: 'Indisponibil',
        [INCOMPLETE]: 'incomplet',
        [ERROR]: 'eroare',
        [TESTING]: 'testare',
        [NOTICE]: 'notificare',
    },
    // Slovak
    'sk': {
        [CLICK_TO_VERIFY]: 'Kliknutím overte',
        [NOT_A_ROBOT]: 'Nie som robot',
        [VERIFYING]: 'Prebieha overovanie',
        [SUCCESS]: 'Overené',
        [UNAVAILABLE]: 'Nie je k dispozícii',
        [INCOMPLETE]: 'neúplné',
        [ERROR]: 'chyba',
        [TESTING]: 'testovanie',
        [NOTICE]: 'upozornenie',
    },
    // Slovenian
    'sl': {
        [CLICK_TO_VERIFY]: 'Kliknite za preverjanje',
        [NOT_A_ROBOT]: 'Nisem robot',
        [VERIFYING]: 'Preverjanje poteka',
        [SUCCESS]: 'Preverjeno',
        [UNAVAILABLE]: 'Ni na voljo',
        [INCOMPLETE]: 'nedokončano',
        [ERROR]: 'napaka',
        [TESTING]: 'preskušanje',
        [NOTICE]: 'obvestilo',
    },
    // Catalan
    'ca': {
        [CLICK_TO_VERIFY]: 'Feu clic per verificar',
        [NOT_A_ROBOT]: 'No soc un robot',
        [VERIFYING]: 'Verificació en curs',
        [SUCCESS]: 'Verificat',
        [UNAVAILABLE]: 'No disponible',
        [INCOMPLETE]: 'incomplet',
        [ERROR]: 'error',
        [TESTING]: 'prova',
        [NOTICE]: 'avís',
    },
    // Icelandic
    'is': {
        [CLICK_TO_VERIFY]: 'Smelltu til að staðfesta',
        [NOT_A_ROBOT]: 'Ég er ekki vélmenni',
        [VERIFYING]: 'Staðfesting í gangi',
        [SUCCESS]: 'Staðfest',
        [UNAVAILABLE]: 'Ekki í boði',
        [INCOMPLETE]: 'ófullgert',
        [ERROR]: 'villa',
        [TESTING]: 'prófun',
        [NOTICE]: 'tilkynning',
    },
    // Norwegian (Nynorsk)
    'nn': {
        [CLICK_TO_VERIFY]: 'Klikk for å stadfeste',
        [NOT_A_ROBOT]: 'Eg er ikkje ein robot',
        [VERIFYING]: 'Stadfestar',
        [SUCCESS]: 'Stadfesta',
        [UNAVAILABLE]: 'Ikkje tilgjengeleg',
        [INCOMPLETE]: 'ufullstendig',
        [ERROR]: 'feil',
        [TESTING]: 'test',
        [NOTICE]: 'varsel',
    },
    // Serbian (Cyrillic)
    'sr': {
        [CLICK_TO_VERIFY]: 'Кликните за проверу',
        [NOT_A_ROBOT]: 'Нисам робот',
        [VERIFYING]: 'Провера је у току',
        [SUCCESS]: 'Потврђено',
        [UNAVAILABLE]: 'Није доступно',
        [INCOMPLETE]: 'непотпуно',
        [ERROR]: 'грешка',
        [TESTING]: 'тестирање',
        [NOTICE]: 'обавештење',
    },
};

// Norwegian Bokmal language code; shares the `no` translation.
STRINGS.nb = STRINGS.no;

export function getStringSet(lang, name) {
    const strings = STRINGS[lang];
    if (name === 'not-a-robot') {
        return { ...strings, [CLICK_TO_VERIFY]: strings[NOT_A_ROBOT] };
    }
    return strings;
}
