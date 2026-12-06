export interface UserConfiguration {
  AudioLanguagePreference: string;
  SubtitleLanguagePreference: string;
  PlayDefaultAudioTrack: boolean;
  RememberAudioSelections: boolean;
  RememberSubtitleSelections: boolean;
  EnableNextEpisodeAutoPlay: boolean;
  HidePlayedInLatest: boolean;
  HidePlayedInMoreLikeThis: boolean;
  HidePlayedInSuggestions: boolean;
  DisplayMissingEpisodes: boolean;
  SubtitleMode: 'Default' | 'Always' | 'OnlyForced' | 'None' | 'Smart' | 'HearingImpaired';
  ResumeRewindSeconds: number;
  OrderedViews: string[];
  LatestItemsExcludes: string[];
  MyMediaExcludes: string[];
  IntroSkipMode: 'None' | 'ShowButton' | 'AutoSkip';
  EnableLocalPassword: boolean;
  ProfilePin?: string | null;
}

export interface UserPreferences {
  UserId: string;
  Revision: string;
  Configuration: UserConfiguration;
}
